// Command pdns-proxy serves the PowerDNS Authoritative HTTP API on top of the
// Servers.com DNS API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/urfave/cli/v2"

	"github.com/serverscom/pdns-proxy/internal/convert"
	"github.com/serverscom/pdns-proxy/internal/proxy"
	"github.com/serverscom/pdns-proxy/internal/upstream"
)

// version is set at link time: -ldflags "-X main.version=..."
var version = "dev"

func main() {
	app := &cli.App{
		Name:    "pdns-proxy",
		Usage:   "PowerDNS API compatibility layer for Servers.com DNS",
		Version: version,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "listen", Value: ":8081", EnvVars: []string{"LISTEN_ADDR"}, Usage: "address to listen on"},
			&cli.StringFlag{Name: "tls-cert", EnvVars: []string{"TLS_CERT_FILE"}, Usage: "TLS certificate file (enables HTTPS)"},
			&cli.StringFlag{Name: "tls-key", EnvVars: []string{"TLS_KEY_FILE"}, Usage: "TLS key file"},
			&cli.StringFlag{Name: "api-url", Value: upstream.DefaultBaseURL, EnvVars: []string{"SC_API_URL"}, Usage: "Servers.com API endpoint"},
			&cli.StringFlag{Name: "server-id", Value: "localhost", EnvVars: []string{"PDNS_SERVER_ID"}, Usage: "PowerDNS server_id served"},
			&cli.StringFlag{Name: "pdns-version", Value: "4.9.0", EnvVars: []string{"PDNS_VERSION"}, Usage: "version reported in the server object"},
			&cli.StringFlag{Name: "record-name-format", Value: "relative", EnvVars: []string{"SC_RECORD_NAME_FORMAT"}, Usage: "record names sent to Servers.com: relative or fqdn"},
			&cli.StringFlag{Name: "default-email", Value: "hostmaster@{zone}", EnvVars: []string{"DEFAULT_SOA_EMAIL"}, Usage: "SOA email of created zones, {zone} is replaced"},
			&cli.IntFlag{Name: "default-ttl", EnvVars: []string{"DEFAULT_ZONE_TTL"}, Usage: "TTL of created zones, 0 = Servers.com default"},
			&cli.DurationFlag{Name: "zone-cache-ttl", Value: time.Minute, EnvVars: []string{"ZONE_CACHE_TTL"}, Usage: "zone name to domain ID cache TTL, 0 disables"},
			&cli.BoolFlag{Name: "synthesize-apex", Value: true, EnvVars: []string{"SYNTHESIZE_APEX"}, Usage: "add SOA/NS rrsets when Servers.com returns none"},
			&cli.StringSliceFlag{Name: "nameservers", EnvVars: []string{"FALLBACK_NAMESERVERS"}, Usage: "name servers to use when delegation data is unavailable"},
			&cli.DurationFlag{Name: "request-timeout", Value: 60 * time.Second, EnvVars: []string{"REQUEST_TIMEOUT"}, Usage: "time budget for the Servers.com calls of one request"},
			&cli.IntFlag{Name: "retries", Value: 3, EnvVars: []string{"UPSTREAM_RETRIES"}, Usage: "attempts for transient Servers.com errors"},
			&cli.BoolFlag{Name: "verbose", EnvVars: []string{"VERBOSE"}, Usage: "debug logging"},
		},
		Action: run,
	}
	if err := app.Run(os.Args); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(c *cli.Context) error {
	opts := &slog.HandlerOptions{}
	if c.Bool("verbose") {
		opts.Level = slog.LevelDebug
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, opts))
	slog.SetDefault(logger)

	nameFormat, err := convert.ParseNameFormat(c.String("record-name-format"))
	if err != nil {
		return err
	}
	var nameservers []string
	for _, n := range c.StringSlice("nameservers") {
		for _, part := range strings.Split(n, ",") {
			if part = strings.TrimSpace(part); part != "" {
				nameservers = append(nameservers, part)
			}
		}
	}

	pool := upstream.NewPool(c.String("api-url"), "pdns-proxy/"+version, 15*time.Minute)
	srv := proxy.New(proxy.Config{
		ServerID:       c.String("server-id"),
		Version:        c.String("pdns-version"),
		NameFormat:     nameFormat,
		DefaultEmail:   c.String("default-email"),
		DefaultTTL:     c.Int("default-ttl"),
		ZoneCacheTTL:   c.Duration("zone-cache-ttl"),
		SynthesizeApex: c.Bool("synthesize-apex"),
		Nameservers:    nameservers,
		RequestTimeout: c.Duration("request-timeout"),
		Retry:          upstream.Retrier{Attempts: c.Int("retries")},
	}, pool.DNS, logger.With("component", "proxy"))

	e := echo.New()
	e.HideBanner = true
	e.HidePort = true
	e.HTTPErrorHandler = proxy.ErrorHandler(logger)
	e.Use(middleware.Recover())
	e.Use(middleware.BodyLimit("4M"))
	e.Use(middleware.RequestLoggerWithConfig(middleware.RequestLoggerConfig{
		LogMethod: true, LogURI: true, LogStatus: true, LogLatency: true, LogError: true,
		HandleError: true,
		LogValuesFunc: func(_ echo.Context, v middleware.RequestLoggerValues) error {
			level := slog.LevelInfo
			if v.Status >= 500 {
				level = slog.LevelError
			}
			logger.Log(context.Background(), level, "request",
				"method", v.Method, "uri", v.URI, "status", v.Status, "latency_ms", v.Latency.Milliseconds())
			return nil
		},
	}))
	srv.RegisterRoutes(e)

	httpServer := &http.Server{
		Addr:              c.String("listen"),
		Handler:           e,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      c.Duration("request-timeout") + 30*time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", httpServer.Addr, "upstream", c.String("api-url"), "version", version)
		var err error
		if cert, key := c.String("tls-cert"), c.String("tls-key"); cert != "" || key != "" {
			err = httpServer.ListenAndServeTLS(cert, key)
		} else {
			err = httpServer.ListenAndServe()
		}
		if !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("serve: %w", err)
		}
	case sig := <-stop:
		logger.Info("shutting down", "signal", sig.String())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(ctx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}
