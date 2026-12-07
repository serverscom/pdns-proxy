// Package proxy serves the PowerDNS Authoritative HTTP API on top of the
// Servers.com DNS API.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	serverscom "github.com/serverscom/serverscom-go-client/pkg"

	"github.com/serverscom/pdns-proxy/internal/convert"
	"github.com/serverscom/pdns-proxy/internal/pdns"
	"github.com/serverscom/pdns-proxy/internal/upstream"
)

// Config holds the proxy behaviour settings.
type Config struct {
	// ServerID is the only accepted {server_id}, "localhost" in PowerDNS.
	ServerID string
	// Version is reported in the server object.
	Version string
	// NameFormat controls how record names are sent to Servers.com.
	NameFormat convert.NameFormat
	// DefaultEmail is the SOA admin email for new zones; "{zone}" is
	// replaced with the zone name without the trailing dot.
	DefaultEmail string
	// DefaultTTL is the default TTL of new zones; 0 leaves it to Servers.com.
	DefaultTTL int
	// ZoneCacheTTL is how long a zone name to domain ID mapping is cached.
	ZoneCacheTTL time.Duration
	// SynthesizeApex adds SOA and apex NS rrsets when Servers.com returns none.
	SynthesizeApex bool
	// Nameservers are used when delegation data cannot be fetched.
	Nameservers []string
	// RequestTimeout bounds the Servers.com calls of one request.
	RequestTimeout time.Duration
	// Retry configures retries of transient Servers.com errors.
	Retry upstream.Retrier
}

// DNSFactory returns a Servers.com DNS client authenticated with token.
type DNSFactory func(token string) serverscom.DNSService

// Server implements the PowerDNS API handlers.
type Server struct {
	cfg   Config
	dns   DNSFactory
	zones *zoneCache
	locks *keyedMutex
	ns    *nameserverCache
	log   *slog.Logger
}

// New creates a Server.
func New(cfg Config, dns DNSFactory, log *slog.Logger) *Server {
	if cfg.ServerID == "" {
		cfg.ServerID = "localhost"
	}
	if cfg.Version == "" {
		cfg.Version = "4.9.0"
	}
	if cfg.DefaultEmail == "" {
		cfg.DefaultEmail = "hostmaster@{zone}"
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 60 * time.Second
	}
	return &Server{
		cfg:   cfg,
		dns:   dns,
		zones: newZoneCache(cfg.ZoneCacheTTL),
		locks: newKeyedMutex(),
		ns:    &nameserverCache{ttl: time.Hour},
		log:   log,
	}
}

const ctxToken = "pdns-proxy.token"

// RegisterRoutes registers the PowerDNS API routes.
func (s *Server) RegisterRoutes(e *echo.Echo) {
	e.GET("/healthz", func(c echo.Context) error { return c.String(http.StatusOK, "ok") })

	api := e.Group("/api", s.auth)
	api.GET("", s.handleAPIVersions)
	api.GET("/v1", s.handleAPIVersions)
	api.GET("/v1/servers", s.handleListServers)

	srv := api.Group("/v1/servers/:server", s.checkServer)
	srv.GET("", s.handleGetServer)
	srv.GET("/config", emptyList)
	srv.GET("/statistics", emptyList)
	srv.GET("/tsigkeys", emptyList)
	srv.GET("/autoprimaries", emptyList)
	srv.PUT("/cache/flush", s.handleCacheFlush)
	srv.GET("/search-data", s.handleSearch)

	srv.GET("/zones", s.handleListZones)
	srv.POST("/zones", s.handleCreateZone)
	srv.GET("/zones/:zone", s.handleGetZone)
	srv.PATCH("/zones/:zone", s.handlePatchZone)
	srv.PUT("/zones/:zone", s.handleUpdateZone)
	srv.DELETE("/zones/:zone", s.handleDeleteZone)
	srv.GET("/zones/:zone/export", s.handleExportZone)
	srv.PUT("/zones/:zone/notify", s.zoneResult("Notification queued"))
	srv.PUT("/zones/:zone/rectify", s.zoneResult("Rectified"))
	srv.PUT("/zones/:zone/axfr-retrieve", s.handleAXFRRetrieve)
	srv.GET("/zones/:zone/metadata", s.zoneEmptyList)
	srv.GET("/zones/:zone/metadata/:kind", s.handleGetMetadata)
	srv.GET("/zones/:zone/cryptokeys", s.zoneEmptyList)

	for _, path := range []string{"/zones/:zone/metadata", "/zones/:zone/metadata/:kind", "/zones/:zone/cryptokeys", "/zones/:zone/cryptokeys/:id", "/tsigkeys", "/tsigkeys/:id", "/autoprimaries", "/autoprimaries/:id"} {
		srv.Match([]string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}, path, notSupported)
	}
}

// ErrorHandler writes errors in the PowerDNS format: {"error": "..."}.
func ErrorHandler(log *slog.Logger) echo.HTTPErrorHandler {
	return func(err error, c echo.Context) {
		if c.Response().Committed {
			return
		}
		code := http.StatusInternalServerError
		msg := http.StatusText(code)
		var he *echo.HTTPError
		if errors.As(err, &he) {
			code = he.Code
			if m, ok := he.Message.(string); ok {
				msg = m
			} else {
				msg = http.StatusText(code)
			}
		} else {
			log.Error("request failed", "err", err, "method", c.Request().Method, "path", c.Request().URL.Path)
		}
		if c.Request().Method == http.MethodHead {
			_ = c.NoContent(code)
			return
		}
		_ = c.JSON(code, pdns.Error{Error: msg})
	}
}

// auth takes the token from X-API-Key (as PowerDNS does) and passes it on to
// Servers.com as a bearer token. Authorization: Bearer is also accepted.
func (s *Server) auth(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		token := strings.TrimSpace(c.Request().Header.Get("X-API-Key"))
		if token == "" {
			if h := c.Request().Header.Get("Authorization"); len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
				token = strings.TrimSpace(h[7:])
			}
		}
		if token == "" || len(token) > 4096 || strings.ContainsAny(token, "\r\n\t ") {
			return echo.NewHTTPError(http.StatusUnauthorized, "Unauthorized")
		}
		c.Set(ctxToken, token)

		ctx, cancel := context.WithTimeout(c.Request().Context(), s.cfg.RequestTimeout)
		defer cancel()
		c.SetRequest(c.Request().WithContext(ctx))
		return next(c)
	}
}

func (s *Server) checkServer(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if c.Param("server") != s.cfg.ServerID {
			return echo.NewHTTPError(http.StatusNotFound, "Not Found")
		}
		return next(c)
	}
}

// session is the per-request Servers.com access.
type session struct {
	api      upstream.API
	tokenKey string
}

func (s *Server) session(c echo.Context) session {
	token, _ := c.Get(ctxToken).(string)
	return session{
		api:      upstream.API{DNS: s.dns(token), Retry: s.cfg.Retry},
		tokenKey: upstream.TokenKey(token),
	}
}

// upstreamError converts a Servers.com error to a PowerDNS-style HTTP error.
func (s *Server) upstreamError(err error, what string) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return echo.NewHTTPError(http.StatusGatewayTimeout, what+": Servers.com API timed out")
	}
	status := upstream.StatusOf(err)
	msg := upstream.Message(err)
	if msg == "" {
		msg = http.StatusText(status)
	}
	switch status {
	case http.StatusUnauthorized:
		return echo.NewHTTPError(http.StatusUnauthorized, "Unauthorized")
	case http.StatusForbidden:
		return echo.NewHTTPError(http.StatusForbidden, what+": "+msg)
	case http.StatusNotFound:
		return echo.NewHTTPError(http.StatusNotFound, what+": "+msg)
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return echo.NewHTTPError(http.StatusUnprocessableEntity, what+": Servers.com API: "+msg)
	case http.StatusConflict:
		return echo.NewHTTPError(http.StatusConflict, what+": "+msg)
	case http.StatusTooManyRequests:
		return echo.NewHTTPError(http.StatusTooManyRequests, what+": Servers.com API rate limit exceeded")
	}
	s.log.Error("Servers.com API error", "op", what, "status", status, "err", err)
	return echo.NewHTTPError(http.StatusBadGateway, what+": Servers.com API error")
}

func (s *Server) serverObject() pdns.Server {
	url := "/api/v1/servers/" + s.cfg.ServerID
	return pdns.Server{
		Type:       "Server",
		ID:         s.cfg.ServerID,
		DaemonType: "authoritative",
		Version:    s.cfg.Version,
		URL:        url,
		ConfigURL:  url + "/config{/config_setting}",
		ZonesURL:   url + "/zones{/zone}",
	}
}

func (s *Server) handleAPIVersions(c echo.Context) error {
	return c.JSON(http.StatusOK, []pdns.APIVersion{{URL: "/api/v1", Version: 1}})
}

func (s *Server) handleListServers(c echo.Context) error {
	return c.JSON(http.StatusOK, []pdns.Server{s.serverObject()})
}

func (s *Server) handleGetServer(c echo.Context) error {
	return c.JSON(http.StatusOK, s.serverObject())
}

func (s *Server) handleCacheFlush(c echo.Context) error {
	if d := c.QueryParam("domain"); d != "" {
		if name, err := convert.ZoneName(d); err == nil {
			s.zones.drop(s.session(c).tokenKey + "|" + name)
		}
	}
	return c.JSON(http.StatusOK, map[string]any{"count": 0, "result": "Flushed cache."})
}

func emptyList(c echo.Context) error { return c.JSON(http.StatusOK, []any{}) }

func notSupported(c echo.Context) error {
	return echo.NewHTTPError(http.StatusUnprocessableEntity,
		fmt.Sprintf("%s %s is not supported by the Servers.com DNS backend", c.Request().Method, c.Path()))
}
