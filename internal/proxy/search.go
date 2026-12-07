package proxy

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/serverscom/pdns-proxy/internal/convert"
	"github.com/serverscom/pdns-proxy/internal/pdns"
)

// handleSearch implements GET /search-data. Servers.com has no record
// search, so zones are walked one by one until max results are found.
func (s *Server) handleSearch(c echo.Context) error {
	q := strings.ToLower(c.QueryParam("q"))
	if q == "" {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "Query q can't be blank")
	}
	limit := 100
	if v := c.QueryParam("max"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "Invalid max")
		}
		limit = n
	}
	objType := strings.ToLower(c.QueryParam("object_type"))
	if objType == "" {
		objType = "all"
	}
	switch objType {
	case "all", "zone", "record", "comment":
	default:
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "object_type must be one of all, zone, record, comment")
	}

	sess := s.session(c)
	ctx := c.Request().Context()
	results := []pdns.SearchResult{}
	if objType == "comment" {
		return c.JSON(http.StatusOK, results)
	}

	domains, err := sess.api.ListDomains(ctx, "")
	if err != nil {
		return s.upstreamError(err, "Searching")
	}
	for _, d := range domains {
		zone, err := convert.ZoneName(d.Name)
		if err != nil {
			continue
		}
		id := convert.EncodeZoneID(zone)
		if objType != "record" && glob(q, zone) {
			results = append(results, pdns.SearchResult{Name: zone, ObjectType: "zone", ZoneID: id})
			if len(results) >= limit {
				break
			}
		}
		if objType == "zone" {
			continue
		}
		recs, err := sess.api.ListRecords(ctx, d.ID)
		if err != nil {
			return s.upstreamError(err, "Searching")
		}
		for _, r := range recs {
			typ := strings.ToUpper(string(r.Type))
			name := convert.FromUpstreamName(r.Name, zone)
			content := convert.FromUpstream(typ, deref(r.Data), r.Priority)
			if !glob(q, name) && !glob(q, strings.ToLower(content)) {
				continue
			}
			results = append(results, pdns.SearchResult{
				Content: content, Name: name, ObjectType: "record",
				ZoneID: id, Zone: zone, Type: typ, TTL: effectiveTTL(r, d),
			})
			if len(results) >= limit {
				break
			}
		}
		if len(results) >= limit {
			break
		}
	}
	return c.JSON(http.StatusOK, results)
}

// glob matches s against a PowerDNS search pattern: '*' is any run of
// characters, '?' one character; without wildcards the match is exact.
func glob(pattern, s string) bool {
	p, n := 0, 0
	star, mark := -1, 0
	for n < len(s) {
		switch {
		case p < len(pattern) && (pattern[p] == '?' || pattern[p] == s[n]):
			p++
			n++
		case p < len(pattern) && pattern[p] == '*':
			star, mark = p, n
			p++
		case star >= 0:
			p = star + 1
			mark++
			n = mark
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}
