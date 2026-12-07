package proxy_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	. "github.com/onsi/gomega"

	"github.com/serverscom/pdns-proxy/internal/pdns"
	"github.com/serverscom/pdns-proxy/internal/proxy"
	"github.com/serverscom/pdns-proxy/internal/upstream"
	"github.com/serverscom/pdns-proxy/internal/upstream/fakesc"
)

const token = "test-token"

type env struct {
	fake *fakesc.Fake
	url  string
}

func setup(t *testing.T) *env {
	t.Helper()
	fake := fakesc.New(token)
	sc := fake.Start()
	t.Cleanup(sc.Close)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pool := upstream.NewPool(sc.URL+"/v1", "pdns-proxy/test", time.Minute)
	srv := proxy.New(proxy.Config{
		ZoneCacheTTL:   time.Minute,
		SynthesizeApex: true,
		Retry:          upstream.Retrier{Attempts: 2, Backoff: time.Millisecond},
	}, pool.DNS, log)

	e := echo.New()
	e.HTTPErrorHandler = proxy.ErrorHandler(log)
	srv.RegisterRoutes(e)
	ts := httptest.NewServer(e)
	t.Cleanup(ts.Close)
	return &env{fake: fake, url: ts.URL}
}

func (e *env) do(t *testing.T, method, path string, body any) (int, []byte) {
	t.Helper()
	return e.doToken(t, token, method, path, body)
}

func (e *env) doToken(t *testing.T, tok, method, path string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.url+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if tok != "" {
		req.Header.Set("X-API-Key", tok)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func (e *env) zone(t *testing.T, name string) pdns.Zone {
	t.Helper()
	code, body := e.do(t, "GET", "/api/v1/servers/localhost/zones/"+name, nil)
	if code != 200 {
		t.Fatalf("GET zone %s: %d %s", name, code, body)
	}
	var z pdns.Zone
	if err := json.Unmarshal(body, &z); err != nil {
		t.Fatal(err)
	}
	return z
}

func rrset(z pdns.Zone, name, typ string) *pdns.RRSet {
	for _, rr := range *z.RRSets {
		if rr.Name == name && rr.Type == typ {
			return &rr
		}
	}
	return nil
}

func contents(rr *pdns.RRSet) []string {
	if rr == nil {
		return nil
	}
	var out []string
	for _, r := range rr.Records {
		out = append(out, r.Content)
	}
	return out
}

func patch(rrsets ...map[string]any) map[string]any {
	return map[string]any{"rrsets": rrsets}
}

func rr(name, typ, ct string, ttl int, records ...string) map[string]any {
	recs := []map[string]any{}
	for _, c := range records {
		recs = append(recs, map[string]any{"content": c, "disabled": false})
	}
	m := map[string]any{"name": name, "type": typ, "changetype": ct, "records": recs}
	if ttl > 0 {
		m["ttl"] = ttl
	}
	return m
}

func TestAuthAndServers(t *testing.T) {
	g := NewGomegaWithT(t)
	e := setup(t)

	code, _ := e.doToken(t, "", "GET", "/api/v1/servers", nil)
	g.Expect(code).To(Equal(401))

	code, body := e.do(t, "GET", "/api", nil)
	g.Expect(code).To(Equal(200))
	g.Expect(string(body)).To(MatchJSON(`[{"url":"/api/v1","version":1}]`))

	code, body = e.do(t, "GET", "/api/v1/servers/localhost", nil)
	g.Expect(code).To(Equal(200))
	var s pdns.Server
	g.Expect(json.Unmarshal(body, &s)).To(Succeed())
	g.Expect(s.ID).To(Equal("localhost"))
	g.Expect(s.DaemonType).To(Equal("authoritative"))

	code, _ = e.do(t, "GET", "/api/v1/servers/other/zones", nil)
	g.Expect(code).To(Equal(404))

	// The token is checked by Servers.com.
	code, body = e.doToken(t, "wrong", "GET", "/api/v1/servers/localhost/zones", nil)
	g.Expect(code).To(Equal(401))
	g.Expect(string(body)).To(MatchJSON(`{"error":"Unauthorized"}`))
}

func TestCreateZoneWithRRSets(t *testing.T) {
	g := NewGomegaWithT(t)
	e := setup(t)

	code, body := e.do(t, "POST", "/api/v1/servers/localhost/zones", map[string]any{
		"name": "example.com.", "kind": "Native", "nameservers": []string{},
		"rrsets": []map[string]any{
			{"name": "www.example.com.", "type": "A", "ttl": 300, "records": []map[string]any{{"content": "192.0.2.1"}, {"content": "192.0.2.2"}}},
			{"name": "example.com.", "type": "MX", "ttl": 3600, "records": []map[string]any{{"content": "10 mail.example.com."}}},
			{"name": "example.com.", "type": "TXT", "ttl": 3600, "records": []map[string]any{{"content": `"v=spf1 -all"`}}},
			{"name": "_sip._tcp.example.com.", "type": "SRV", "ttl": 3600, "records": []map[string]any{{"content": "10 5 5060 sip.example.com."}}},
		},
	})
	g.Expect(code).To(Equal(201), string(body))

	var z pdns.Zone
	g.Expect(json.Unmarshal(body, &z)).To(Succeed())
	g.Expect(z.ID).To(Equal("example.com."))
	g.Expect(z.Kind).To(Equal("Native"))
	g.Expect(contents(rrset(z, "www.example.com.", "A"))).To(Equal([]string{"192.0.2.1", "192.0.2.2"}))
	g.Expect(rrset(z, "www.example.com.", "A").TTL).To(Equal(300))
	g.Expect(contents(rrset(z, "example.com.", "MX"))).To(Equal([]string{"10 mail.example.com."}))
	g.Expect(contents(rrset(z, "example.com.", "TXT"))).To(Equal([]string{`"v=spf1 -all"`}))
	g.Expect(contents(rrset(z, "_sip._tcp.example.com.", "SRV"))).To(Equal([]string{"10 5 5060 sip.example.com."}))
	g.Expect(contents(rrset(z, "example.com.", "NS"))).To(Equal([]string{"ns1.fake-dns.net.", "ns2.fake-dns.net."}))
	g.Expect(contents(rrset(z, "example.com.", "SOA"))).To(HaveLen(1))
	g.Expect(z.Serial).To(Equal(uint32(2025010101)))

	// What Servers.com received: relative names, bare hostnames, unquoted TXT.
	id := e.fake.DomainID("example.com")
	stored := map[string]string{}
	for _, r := range e.fake.Records(id) {
		stored[r.Type+" "+r.Name] = *r.Data
	}
	g.Expect(stored).To(HaveKeyWithValue("MX @", "mail.example.com"))
	g.Expect(stored).To(HaveKeyWithValue("TXT @", "v=spf1 -all"))
	g.Expect(stored).To(HaveKeyWithValue("SRV _sip._tcp", "10 5 5060 sip.example.com"))

	code, _ = e.do(t, "POST", "/api/v1/servers/localhost/zones", map[string]any{"name": "example.com.", "kind": "Native"})
	g.Expect(code).To(Equal(409))

	code, _ = e.do(t, "POST", "/api/v1/servers/localhost/zones", map[string]any{"name": "other.com.", "kind": "Slave", "masters": []string{"192.0.2.1"}})
	g.Expect(code).To(Equal(422))
}

func TestCreateZoneInvalidRRSetCreatesNothing(t *testing.T) {
	g := NewGomegaWithT(t)
	e := setup(t)

	code, body := e.do(t, "POST", "/api/v1/servers/localhost/zones", map[string]any{
		"name": "example.com.", "kind": "Native",
		"rrsets": []map[string]any{{"name": "www.example.com.", "type": "A", "ttl": 300, "records": []map[string]any{{"content": "not-an-ip"}}}},
	})
	g.Expect(code).To(Equal(422))
	g.Expect(string(body)).To(ContainSubstring("invalid IPv4"))
	g.Expect(e.fake.Writes()).To(BeEmpty())
}

func TestListZones(t *testing.T) {
	g := NewGomegaWithT(t)
	e := setup(t)
	e.fake.AddDomain("b.com")
	e.fake.AddDomain("a.com")

	code, body := e.do(t, "GET", "/api/v1/servers/localhost/zones", nil)
	g.Expect(code).To(Equal(200))
	var zones []map[string]any
	g.Expect(json.Unmarshal(body, &zones)).To(Succeed())
	g.Expect(zones).To(HaveLen(2))
	g.Expect(zones[0]["name"]).To(Equal("a.com."))
	g.Expect(zones[0]).NotTo(HaveKey("rrsets"))

	code, body = e.do(t, "GET", "/api/v1/servers/localhost/zones?zone=b.com.", nil)
	g.Expect(code).To(Equal(200))
	g.Expect(json.Unmarshal(body, &zones)).To(Succeed())
	g.Expect(zones).To(HaveLen(1))
	g.Expect(zones[0]["id"]).To(Equal("b.com."))
}

func TestPatchChangeTypes(t *testing.T) {
	g := NewGomegaWithT(t)
	e := setup(t)
	id := e.fake.AddDomain("example.com")
	e.fake.AddRecord(id, "www", "A", "192.0.2.1", 300, nil)
	e.fake.AddRecord(id, "www", "A", "192.0.2.2", 300, nil)
	e.fake.Writes()

	path := "/api/v1/servers/localhost/zones/example.com."

	// REPLACE keeps .1, changes .2 into .3 in place, adds .4.
	code, body := e.do(t, "PATCH", path, patch(rr("www.example.com.", "A", "REPLACE", 300, "192.0.2.1", "192.0.2.3", "192.0.2.4")))
	g.Expect(code).To(Equal(204), string(body))
	g.Expect(e.fake.Writes()).To(HaveLen(2)) // one PUT, one POST
	g.Expect(contents(rrset(e.zone(t, "example.com."), "www.example.com.", "A"))).To(Equal([]string{"192.0.2.1", "192.0.2.3", "192.0.2.4"}))

	// The same REPLACE again is a no-op.
	code, _ = e.do(t, "PATCH", path, patch(rr("www.example.com.", "A", "REPLACE", 300, "192.0.2.4", "192.0.2.3", "192.0.2.1")))
	g.Expect(code).To(Equal(204))
	g.Expect(e.fake.Writes()).To(BeEmpty())

	// A TTL change updates every record.
	code, _ = e.do(t, "PATCH", path, patch(rr("www.example.com.", "A", "REPLACE", 600, "192.0.2.1", "192.0.2.3", "192.0.2.4")))
	g.Expect(code).To(Equal(204))
	g.Expect(e.fake.Writes()).To(HaveLen(3))
	g.Expect(rrset(e.zone(t, "example.com."), "www.example.com.", "A").TTL).To(Equal(600))

	// EXTEND and PRUNE (PowerDNS 5).
	code, _ = e.do(t, "PATCH", path, patch(rr("www.example.com.", "A", "EXTEND", 0, "192.0.2.9")))
	g.Expect(code).To(Equal(204))
	code, _ = e.do(t, "PATCH", path, patch(rr("www.example.com.", "A", "PRUNE", 0, "192.0.2.1", "192.0.2.3")))
	g.Expect(code).To(Equal(204))
	www := rrset(e.zone(t, "example.com."), "www.example.com.", "A")
	g.Expect(contents(www)).To(Equal([]string{"192.0.2.4", "192.0.2.9"}))
	g.Expect(www.TTL).To(Equal(600))

	// DELETE.
	code, _ = e.do(t, "PATCH", path, patch(map[string]any{"name": "www.example.com.", "type": "A", "changetype": "DELETE"}))
	g.Expect(code).To(Equal(204))
	g.Expect(rrset(e.zone(t, "example.com."), "www.example.com.", "A")).To(BeNil())
}

func TestPatchCNAMEReplacesA(t *testing.T) {
	g := NewGomegaWithT(t)
	e := setup(t)
	id := e.fake.AddDomain("example.com")
	e.fake.AddRecord(id, "app", "A", "192.0.2.1", 300, nil)

	code, body := e.do(t, "PATCH", "/api/v1/servers/localhost/zones/example.com.", patch(
		rr("app.example.com.", "CNAME", "REPLACE", 300, "lb.example.net."),
		map[string]any{"name": "app.example.com.", "type": "A", "changetype": "DELETE"},
	))
	g.Expect(code).To(Equal(204), string(body))
	z := e.zone(t, "example.com.")
	g.Expect(rrset(z, "app.example.com.", "A")).To(BeNil())
	g.Expect(contents(rrset(z, "app.example.com.", "CNAME"))).To(Equal([]string{"lb.example.net."}))
}

func TestPatchValidation(t *testing.T) {
	g := NewGomegaWithT(t)
	e := setup(t)
	id := e.fake.AddDomain("example.com")
	e.fake.AddRecord(id, "app", "A", "192.0.2.1", 300, nil)
	e.fake.Writes()
	path := "/api/v1/servers/localhost/zones/example.com."

	cases := map[string]map[string]any{
		"CNAME conflict":   patch(rr("app.example.com.", "CNAME", "REPLACE", 300, "lb.example.net.")),
		"out of zone":      patch(rr("www.other.com.", "A", "REPLACE", 300, "192.0.2.1")),
		"not canonical":    patch(rr("www.example.com", "A", "REPLACE", 300, "192.0.2.1")),
		"SOA":              patch(rr("example.com.", "SOA", "REPLACE", 300, "a. b. 1 2 3 4 5")),
		"unsupported type": patch(rr("example.com.", "SSHFP", "REPLACE", 300, "1 1 abcdef")),
		"bad content":      patch(rr("www.example.com.", "AAAA", "REPLACE", 300, "192.0.2.1")),
		"no changetype":    patch(rr("www.example.com.", "A", "", 300, "192.0.2.1")),
		"duplicate rrset": patch(
			rr("www.example.com.", "A", "REPLACE", 300, "192.0.2.1"),
			rr("www.example.com.", "A", "DELETE", 0)),
		"disabled": patch(map[string]any{"name": "www.example.com.", "type": "A", "changetype": "REPLACE", "ttl": 300,
			"records": []map[string]any{{"content": "192.0.2.1", "disabled": true}}}),
		"apex CNAME": patch(rr("example.com.", "CNAME", "REPLACE", 300, "lb.example.net.")),
	}
	for name, body := range cases {
		code, resp := e.do(t, "PATCH", path, body)
		g.Expect(code).To(Equal(422), name+": "+string(resp))
		var perr pdns.Error
		g.Expect(json.Unmarshal(resp, &perr)).To(Succeed(), name)
		g.Expect(perr.Error).NotTo(BeEmpty(), name)
	}
	// Nothing reached Servers.com.
	g.Expect(e.fake.Writes()).To(BeEmpty())
}

func TestPatchRollback(t *testing.T) {
	g := NewGomegaWithT(t)
	e := setup(t)
	id := e.fake.AddDomain("example.com")
	e.fake.AddRecord(id, "old", "A", "192.0.2.1", 300, nil)
	before := e.fake.Records(id)

	var posts atomic.Int32
	e.fake.Fail = func(r *http.Request) int {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/records") && posts.Add(1) == 2 {
			return 422
		}
		return 0
	}

	code, body := e.do(t, "PATCH", "/api/v1/servers/localhost/zones/example.com.", patch(
		map[string]any{"name": "old.example.com.", "type": "A", "changetype": "DELETE"},
		rr("a.example.com.", "A", "REPLACE", 300, "192.0.2.10"),
		rr("b.example.com.", "A", "REPLACE", 300, "192.0.2.11"),
	))
	g.Expect(code).To(Equal(422), string(body))
	g.Expect(string(body)).To(ContainSubstring("b.example.com. IN A"))

	e.fake.Fail = nil
	after := e.fake.Records(id)
	var b, a []string
	for _, r := range before {
		b = append(b, fmt.Sprintf("%s %s %s %d", r.Name, r.Type, *r.Data, *r.TTL))
	}
	for _, r := range after {
		a = append(a, fmt.Sprintf("%s %s %s %d", r.Name, r.Type, *r.Data, *r.TTL))
	}
	g.Expect(a).To(ConsistOf(b))
}

func TestPagination(t *testing.T) {
	g := NewGomegaWithT(t)
	e := setup(t)
	id := e.fake.AddDomain("example.com")
	for i := 0; i < 250; i++ {
		e.fake.AddRecord(id, fmt.Sprintf("h%d", i), "A", fmt.Sprintf("10.0.%d.%d", i/256, i%256), 300, nil)
	}
	z := e.zone(t, "example.com.")
	g.Expect(*z.RRSets).To(HaveLen(250 + 2)) // + SOA + NS
}

func TestGetZoneFiltersAndExport(t *testing.T) {
	g := NewGomegaWithT(t)
	e := setup(t)
	id := e.fake.AddDomain("example.com")
	e.fake.AddRecord(id, "www", "A", "192.0.2.1", 300, nil)
	e.fake.AddRecord(id, "www", "AAAA", "2001:db8::1", 300, nil)

	code, body := e.do(t, "GET", "/api/v1/servers/localhost/zones/example.com.?rrset_name=www.example.com.&rrset_type=AAAA", nil)
	g.Expect(code).To(Equal(200))
	var z pdns.Zone
	g.Expect(json.Unmarshal(body, &z)).To(Succeed())
	g.Expect(*z.RRSets).To(HaveLen(1))
	g.Expect((*z.RRSets)[0].Records[0].Content).To(Equal("2001:db8::1"))

	code, body = e.do(t, "GET", "/api/v1/servers/localhost/zones/example.com.?rrsets=false", nil)
	g.Expect(code).To(Equal(200))
	g.Expect(string(body)).NotTo(ContainSubstring(`"rrsets"`))

	code, body = e.do(t, "GET", "/api/v1/servers/localhost/zones/example.com./export", nil)
	g.Expect(code).To(Equal(200))
	g.Expect(string(body)).To(HavePrefix("example.com.\t3600\tIN\tSOA\t"))
	g.Expect(string(body)).To(ContainSubstring("www.example.com.\t300\tIN\tA\t192.0.2.1\n"))
}

func TestDeleteZoneAndNotFound(t *testing.T) {
	g := NewGomegaWithT(t)
	e := setup(t)
	e.fake.AddDomain("example.com")

	code, body := e.do(t, "GET", "/api/v1/servers/localhost/zones/missing.com.", nil)
	g.Expect(code).To(Equal(404))
	g.Expect(string(body)).To(MatchJSON(`{"error":"Could not find domain 'missing.com.'"}`))

	code, _ = e.do(t, "DELETE", "/api/v1/servers/localhost/zones/example.com.", nil)
	g.Expect(code).To(Equal(204))
	code, _ = e.do(t, "GET", "/api/v1/servers/localhost/zones/example.com.", nil)
	g.Expect(code).To(Equal(404))
}

func TestStaleCacheIsRefreshed(t *testing.T) {
	g := NewGomegaWithT(t)
	e := setup(t)
	id := e.fake.AddDomain("example.com")
	_ = e.zone(t, "example.com.") // cache the domain id

	// The zone is re-created behind the proxy's back.
	code, _ := e.do(t, "DELETE", "/api/v1/servers/localhost/zones/example.com.", nil)
	g.Expect(code).To(Equal(204))
	newID := e.fake.AddDomain("example.com")
	g.Expect(newID).NotTo(Equal(id))
	e.fake.AddRecord(newID, "www", "A", "192.0.2.7", 300, nil)

	g.Expect(contents(rrset(e.zone(t, "example.com."), "www.example.com.", "A"))).To(Equal([]string{"192.0.2.7"}))
}

func TestSearch(t *testing.T) {
	g := NewGomegaWithT(t)
	e := setup(t)
	id := e.fake.AddDomain("example.com")
	e.fake.AddRecord(id, "www", "A", "192.0.2.1", 300, nil)
	e.fake.AddRecord(id, "api", "A", "192.0.2.2", 300, nil)

	code, body := e.do(t, "GET", "/api/v1/servers/localhost/search-data?q=www*&max=10", nil)
	g.Expect(code).To(Equal(200))
	var res []pdns.SearchResult
	g.Expect(json.Unmarshal(body, &res)).To(Succeed())
	g.Expect(res).To(HaveLen(1))
	g.Expect(res[0].Name).To(Equal("www.example.com."))
	g.Expect(res[0].Zone).To(Equal("example.com."))
}

func TestStubs(t *testing.T) {
	g := NewGomegaWithT(t)
	e := setup(t)
	e.fake.AddDomain("example.com")

	code, body := e.do(t, "GET", "/api/v1/servers/localhost/zones/example.com./metadata", nil)
	g.Expect(code).To(Equal(200))
	g.Expect(string(body)).To(MatchJSON(`[]`))

	code, _ = e.do(t, "PUT", "/api/v1/servers/localhost/zones/example.com./notify", nil)
	g.Expect(code).To(Equal(200))

	code, _ = e.do(t, "PUT", "/api/v1/servers/localhost/zones/example.com.", map[string]any{"kind": "Master"})
	g.Expect(code).To(Equal(204))

	code, _ = e.do(t, "POST", "/api/v1/servers/localhost/zones/example.com./cryptokeys", map[string]any{})
	g.Expect(code).To(Equal(422))
}
