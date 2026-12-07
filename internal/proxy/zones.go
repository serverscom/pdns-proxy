package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	serverscom "github.com/serverscom/serverscom-go-client/pkg"

	"github.com/serverscom/pdns-proxy/internal/convert"
	"github.com/serverscom/pdns-proxy/internal/pdns"
	"github.com/serverscom/pdns-proxy/internal/upstream"
)

var errZoneNotFound = errors.New("zone not found")

func zoneNotFound(name string) error {
	return echo.NewHTTPError(http.StatusNotFound, fmt.Sprintf("Could not find domain '%s'", name))
}

// zoneParam decodes and normalizes the :zone path parameter.
func zoneParam(c echo.Context) (string, error) {
	id, err := convert.DecodeZoneID(c.Param("zone"))
	if err != nil {
		return "", echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	name, err := convert.ZoneName(id)
	if err != nil {
		return "", echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	return name, nil
}

// resolveDomain finds the Servers.com domain for a zone name.
func (s *Server) resolveDomain(ctx context.Context, sess session, zone string) (serverscom.DNSDomain, error) {
	key := sess.tokenKey + "|" + zone
	if d, ok := s.zones.get(key); ok {
		return d, nil
	}
	d, err := sess.api.FindDomain(ctx, strings.TrimSuffix(zone, "."))
	if err != nil {
		return serverscom.DNSDomain{}, err
	}
	if d == nil {
		return serverscom.DNSDomain{}, errZoneNotFound
	}
	s.zones.put(key, *d)
	return *d, nil
}

// loadZone resolves the zone and lists its records. A cached domain ID that
// no longer exists (zone re-created elsewhere) is looked up once more.
func (s *Server) loadZone(c echo.Context, sess session) (string, serverscom.DNSDomain, []serverscom.DNSRecord, error) {
	zone, err := zoneParam(c)
	if err != nil {
		return "", serverscom.DNSDomain{}, nil, err
	}
	ctx := c.Request().Context()
	for attempt := 0; attempt < 2; attempt++ {
		d, err := s.resolveDomain(ctx, sess, zone)
		if errors.Is(err, errZoneNotFound) {
			return "", d, nil, zoneNotFound(zone)
		}
		if err != nil {
			return "", d, nil, s.upstreamError(err, "Finding zone")
		}
		recs, err := sess.api.ListRecords(ctx, d.ID)
		if err == nil {
			return zone, d, recs, nil
		}
		if upstream.StatusOf(err) != http.StatusNotFound {
			return "", d, nil, s.upstreamError(err, "Listing records")
		}
		s.zones.drop(sess.tokenKey + "|" + zone)
	}
	return "", serverscom.DNSDomain{}, nil, zoneNotFound(zone)
}

func (s *Server) zoneObject(name string, d serverscom.DNSDomain) pdns.Zone {
	id := convert.EncodeZoneID(name)
	serial := uint32(d.Updated.Unix())
	return pdns.Zone{
		ID:               id,
		Name:             name,
		Type:             "Zone",
		URL:              "/api/v1/servers/" + s.cfg.ServerID + "/zones/" + id,
		Kind:             "Native",
		Serial:           serial,
		EditedSerial:     serial,
		Masters:          []string{},
		Account:          "",
		MasterTSIGKeyIDs: []string{},
		SlaveTSIGKeyIDs:  []string{},
	}
}

// nameservers returns the Servers.com name servers as absolute names.
func (s *Server) nameservers(ctx context.Context, sess session) []string {
	if ns, ok := s.ns.get(); ok {
		return ns
	}
	data, err := sess.api.DelegationData(ctx)
	if err != nil || len(data.Nameservers) == 0 {
		s.log.Debug("delegation data unavailable, using configured nameservers", "err", err)
		out := make([]string, 0, len(s.cfg.Nameservers))
		for _, n := range s.cfg.Nameservers {
			out = append(out, convert.Absolute(strings.ToLower(n)))
		}
		return out
	}
	out := make([]string, 0, len(data.Nameservers))
	for _, n := range data.Nameservers {
		out = append(out, convert.Absolute(strings.ToLower(n)))
	}
	s.ns.put(out)
	return out
}

// buildZone renders a zone with its rrsets from Servers.com records.
func (s *Server) buildZone(ctx context.Context, sess session, zone string, d serverscom.DNSDomain, recs []serverscom.DNSRecord) pdns.Zone {
	z := s.zoneObject(zone, d)

	type key struct{ name, typ string }
	sets := map[key]*pdns.RRSet{}
	var order []key
	latest := d.Updated
	var soaSerial uint32

	for _, r := range recs {
		typ := strings.ToUpper(string(r.Type))
		name := convert.FromUpstreamName(r.Name, zone)
		content := convert.FromUpstream(typ, deref(r.Data), r.Priority)
		ttl := effectiveTTL(r, d)
		if r.Updated.After(latest) {
			latest = r.Updated
		}
		if typ == "SOA" {
			if f := strings.Fields(content); len(f) == 7 {
				if v, err := strconv.ParseUint(f[2], 10, 32); err == nil {
					soaSerial = uint32(v)
				}
			}
		}
		k := key{name, typ}
		set, ok := sets[k]
		if !ok {
			set = &pdns.RRSet{Name: name, Type: typ, TTL: ttl, Records: []pdns.Record{}, Comments: []pdns.Comment{}}
			sets[k] = set
			order = append(order, k)
		}
		if ttl < set.TTL {
			set.TTL = ttl
		}
		set.Records = append(set.Records, pdns.Record{Content: content})
	}

	z.Serial = uint32(latest.Unix())
	if soaSerial != 0 {
		z.Serial = soaSerial
	}
	z.EditedSerial = z.Serial

	if s.cfg.SynthesizeApex {
		defTTL := d.TTL
		if defTTL <= 0 {
			defTTL = 3600
		}
		_, hasSOA := sets[key{zone, "SOA"}]
		_, hasNS := sets[key{zone, "NS"}]
		var ns []string
		if !hasSOA || !hasNS {
			ns = s.nameservers(ctx, sess)
		}
		if !hasSOA && len(ns) > 0 {
			k := key{zone, "SOA"}
			sets[k] = &pdns.RRSet{
				Name: zone, Type: "SOA", TTL: defTTL,
				Records: []pdns.Record{{Content: fmt.Sprintf("%s %s %d 10800 3600 604800 %d",
					ns[0], convert.EmailToRName(d.Email), z.Serial, defTTL)}},
				Comments: []pdns.Comment{},
			}
			order = append(order, k)
		}
		if !hasNS && len(ns) > 0 {
			k := key{zone, "NS"}
			set := &pdns.RRSet{Name: zone, Type: "NS", TTL: defTTL, Records: []pdns.Record{}, Comments: []pdns.Comment{}}
			for _, n := range ns {
				set.Records = append(set.Records, pdns.Record{Content: n})
			}
			sets[k] = set
			order = append(order, k)
		}
	}

	rrsets := make([]pdns.RRSet, 0, len(order))
	for _, k := range order {
		set := sets[k]
		sort.Slice(set.Records, func(i, j int) bool { return set.Records[i].Content < set.Records[j].Content })
		rrsets = append(rrsets, *set)
	}
	sort.SliceStable(rrsets, func(i, j int) bool {
		if rrsets[i].Name != rrsets[j].Name {
			// The apex first, then names in DNS order of their labels.
			return dnsLess(rrsets[i].Name, rrsets[j].Name)
		}
		if rrsets[i].Type == "SOA" || rrsets[j].Type == "SOA" {
			return rrsets[i].Type == "SOA"
		}
		return rrsets[i].Type < rrsets[j].Type
	})
	z.RRSets = &rrsets
	return z
}

func dnsLess(a, b string) bool {
	la := strings.Split(strings.TrimSuffix(a, "."), ".")
	lb := strings.Split(strings.TrimSuffix(b, "."), ".")
	for i, j := len(la)-1, len(lb)-1; i >= 0 && j >= 0; i, j = i-1, j-1 {
		if la[i] != lb[j] {
			return la[i] < lb[j]
		}
	}
	return len(la) < len(lb)
}

func effectiveTTL(r serverscom.DNSRecord, d serverscom.DNSDomain) int {
	if r.TTL != nil {
		return *r.TTL
	}
	if d.TTL > 0 {
		return d.TTL
	}
	return 3600
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (s *Server) handleListZones(c echo.Context) error {
	sess := s.session(c)
	ctx := c.Request().Context()

	var filter, search string
	if z := c.QueryParam("zone"); z != "" {
		name, err := convert.ZoneName(z)
		if err != nil {
			return echo.NewHTTPError(http.StatusUnprocessableEntity, err.Error())
		}
		filter, search = name, strings.TrimSuffix(name, ".")
	}
	domains, err := sess.api.ListDomains(ctx, search)
	if err != nil {
		return s.upstreamError(err, "Listing zones")
	}
	zones := make([]pdns.Zone, 0, len(domains))
	for _, d := range domains {
		name, err := convert.ZoneName(d.Name)
		if err != nil || (filter != "" && name != filter) {
			continue
		}
		s.zones.put(sess.tokenKey+"|"+name, d)
		zones = append(zones, s.zoneObject(name, d))
	}
	sort.Slice(zones, func(i, j int) bool { return zones[i].Name < zones[j].Name })
	return c.JSON(http.StatusOK, zones)
}

func (s *Server) handleGetZone(c echo.Context) error {
	sess := s.session(c)
	zone, d, recs, err := s.loadZone(c, sess)
	if err != nil {
		return err
	}
	z := s.buildZone(c.Request().Context(), sess, zone, d, recs)

	if c.QueryParam("rrsets") == "false" {
		z.RRSets = nil
		return c.JSON(http.StatusOK, z)
	}
	if fname, ftype := c.QueryParam("rrset_name"), strings.ToUpper(c.QueryParam("rrset_type")); fname != "" || ftype != "" {
		if fname == "" {
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "rrset_type requires rrset_name")
		}
		fname = strings.ToLower(convert.Absolute(fname))
		filtered := []pdns.RRSet{}
		for _, rr := range *z.RRSets {
			if rr.Name == fname && (ftype == "" || rr.Type == ftype) {
				filtered = append(filtered, rr)
			}
		}
		z.RRSets = &filtered
	}
	return c.JSON(http.StatusOK, z)
}

func (s *Server) handleExportZone(c echo.Context) error {
	sess := s.session(c)
	zone, d, recs, err := s.loadZone(c, sess)
	if err != nil {
		return err
	}
	z := s.buildZone(c.Request().Context(), sess, zone, d, recs)
	var b strings.Builder
	for _, rr := range *z.RRSets {
		for _, r := range rr.Records {
			fmt.Fprintf(&b, "%s\t%d\tIN\t%s\t%s\n", rr.Name, rr.TTL, rr.Type, r.Content)
		}
	}
	return c.Blob(http.StatusOK, "text/plain; charset=us-ascii", []byte(b.String()))
}

func checkKind(kind string, masters []string) error {
	switch strings.ToLower(kind) {
	case "", "native", "master", "primary":
	default:
		return echo.NewHTTPError(http.StatusUnprocessableEntity,
			fmt.Sprintf("Zone kind '%s' is not supported: Servers.com hosts primary zones only", kind))
	}
	if len(masters) > 0 {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "Masters are not supported: Servers.com hosts primary zones only")
	}
	return nil
}

func (s *Server) handleCreateZone(c echo.Context) error {
	var in pdns.ZoneCreate
	if err := json.NewDecoder(c.Request().Body).Decode(&in); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "Invalid JSON: "+err.Error())
	}
	zone, err := convert.ZoneName(in.Name)
	if err != nil {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, err.Error())
	}
	if err := checkKind(in.Kind, in.Masters); err != nil {
		return err
	}
	if in.DNSSEC {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "DNSSEC is not supported by the Servers.com DNS backend")
	}

	email := strings.ReplaceAll(s.cfg.DefaultEmail, "{zone}", strings.TrimSuffix(zone, "."))
	ttl := s.cfg.DefaultTTL
	var rrsets []pdns.RRSetPatch
	for _, rr := range in.RRSets {
		if strings.EqualFold(rr.Type, "SOA") {
			// The SOA is generated by Servers.com; take what maps onto a domain.
			if rr.Records != nil && len(*rr.Records) > 0 {
				if f := strings.Fields((*rr.Records)[0].Content); len(f) == 7 {
					email = convert.RNameToEmail(f[1])
				}
			}
			if rr.TTL != nil && *rr.TTL > 0 {
				ttl = *rr.TTL
			}
			continue
		}
		rrsets = append(rrsets, rr)
	}

	sess := s.session(c)
	ctx := c.Request().Context()
	defer s.locks.lock(sess.tokenKey + "|" + zone)()

	// Validate the rrsets before anything is created.
	probe := serverscom.DNSDomain{Name: strings.TrimSuffix(zone, "."), TTL: ttl}
	if _, err := s.planChanges(zone, probe, nil, rrsets, "REPLACE"); err != nil {
		return err
	}

	existing, err := sess.api.FindDomain(ctx, strings.TrimSuffix(zone, "."))
	if err != nil {
		return s.upstreamError(err, "Creating zone")
	}
	if existing != nil {
		return echo.NewHTTPError(http.StatusConflict, fmt.Sprintf("Domain '%s' already exists", zone))
	}

	d, err := sess.api.CreateDomain(ctx, serverscom.DNSDomainCreateInput{
		Name:  strings.TrimSuffix(zone, "."),
		Email: email,
		TTL:   ttl,
	})
	if err != nil {
		return s.upstreamError(err, "Creating zone")
	}
	s.zones.put(sess.tokenKey+"|"+zone, *d)

	recs, err := s.applyRRSets(ctx, sess, zone, *d, rrsets)
	if err != nil {
		// Leave nothing half-created behind.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if delErr := sess.api.DeleteDomain(cleanup, d.ID); delErr != nil {
			s.log.Error("could not remove partially created zone", "zone", zone, "err", delErr)
		}
		s.zones.drop(sess.tokenKey + "|" + zone)
		return err
	}

	z := s.buildZone(ctx, sess, zone, *d, recs)
	z.Nameservers = []string{}
	c.Response().Header().Set("Location", z.URL)
	return c.JSON(http.StatusCreated, z)
}

// applyRRSets applies rrsets to a fresh zone and returns its records.
func (s *Server) applyRRSets(ctx context.Context, sess session, zone string, d serverscom.DNSDomain, rrsets []pdns.RRSetPatch) ([]serverscom.DNSRecord, error) {
	recs, err := sess.api.ListRecords(ctx, d.ID)
	if err != nil {
		return nil, s.upstreamError(err, "Listing records")
	}
	if len(rrsets) == 0 {
		return recs, nil
	}
	p, err := s.planChanges(zone, d, recs, rrsets, "REPLACE")
	if err != nil {
		return nil, err
	}
	if err := s.apply(ctx, sess, d.ID, p); err != nil {
		return nil, err
	}
	recs, err = sess.api.ListRecords(ctx, d.ID)
	if err != nil {
		return nil, s.upstreamError(err, "Listing records")
	}
	return recs, nil
}

func (s *Server) handleUpdateZone(c echo.Context) error {
	var in pdns.ZoneUpdate
	if err := json.NewDecoder(c.Request().Body).Decode(&in); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "Invalid JSON: "+err.Error())
	}
	if err := checkKind(in.Kind, in.Masters); err != nil {
		return err
	}
	if in.DNSSEC {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "DNSSEC is not supported by the Servers.com DNS backend")
	}
	zone, err := zoneParam(c)
	if err != nil {
		return err
	}
	sess := s.session(c)
	if _, err := s.resolveDomain(c.Request().Context(), sess, zone); err != nil {
		if errors.Is(err, errZoneNotFound) {
			return zoneNotFound(zone)
		}
		return s.upstreamError(err, "Finding zone")
	}
	// Zone properties (kind, account, SOA-EDIT...) have no Servers.com
	// counterpart; accepting the no-op keeps clients that set them working.
	return c.NoContent(http.StatusNoContent)
}

func (s *Server) handleDeleteZone(c echo.Context) error {
	zone, err := zoneParam(c)
	if err != nil {
		return err
	}
	sess := s.session(c)
	ctx := c.Request().Context()
	defer s.locks.lock(sess.tokenKey + "|" + zone)()

	d, err := s.resolveDomain(ctx, sess, zone)
	if errors.Is(err, errZoneNotFound) {
		return zoneNotFound(zone)
	}
	if err != nil {
		return s.upstreamError(err, "Finding zone")
	}
	s.zones.drop(sess.tokenKey + "|" + zone)
	if err := sess.api.DeleteDomain(ctx, d.ID); err != nil {
		if upstream.StatusOf(err) == http.StatusNotFound {
			return zoneNotFound(zone)
		}
		return s.upstreamError(err, "Deleting zone")
	}
	return c.NoContent(http.StatusNoContent)
}

func (s *Server) handlePatchZone(c echo.Context) error {
	var in pdns.ZonePatch
	if err := json.NewDecoder(c.Request().Body).Decode(&in); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "Invalid JSON: "+err.Error())
	}
	zone, err := zoneParam(c)
	if err != nil {
		return err
	}
	sess := s.session(c)
	defer s.locks.lock(sess.tokenKey + "|" + zone)()

	zone, d, recs, err := s.loadZone(c, sess)
	if err != nil {
		return err
	}
	p, err := s.planChanges(zone, d, recs, in.RRSets, "")
	if err != nil {
		return err
	}
	if err := s.apply(c.Request().Context(), sess, d.ID, p); err != nil {
		return err
	}
	return c.NoContent(http.StatusNoContent)
}

// requireZone resolves the zone of the request or fails with 404.
func (s *Server) requireZone(c echo.Context) (string, error) {
	zone, err := zoneParam(c)
	if err != nil {
		return "", err
	}
	if _, err := s.resolveDomain(c.Request().Context(), s.session(c), zone); err != nil {
		if errors.Is(err, errZoneNotFound) {
			return "", zoneNotFound(zone)
		}
		return "", s.upstreamError(err, "Finding zone")
	}
	return zone, nil
}

func (s *Server) zoneResult(result string) echo.HandlerFunc {
	return func(c echo.Context) error {
		if _, err := s.requireZone(c); err != nil {
			return err
		}
		return c.JSON(http.StatusOK, map[string]string{"result": result})
	}
}

func (s *Server) zoneEmptyList(c echo.Context) error {
	if _, err := s.requireZone(c); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, []any{})
}

func (s *Server) handleAXFRRetrieve(c echo.Context) error {
	zone, err := s.requireZone(c)
	if err != nil {
		return err
	}
	return echo.NewHTTPError(http.StatusUnprocessableEntity, fmt.Sprintf("Domain '%s' is not a secondary domain", zone))
}

func (s *Server) handleGetMetadata(c echo.Context) error {
	if _, err := s.requireZone(c); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, pdns.Metadata{Type: "Metadata", Kind: c.Param("kind"), Metadata: []string{}})
}
