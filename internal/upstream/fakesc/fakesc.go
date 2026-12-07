// Package fakesc is an in-memory Servers.com DNS API for tests. It follows
// the public API documentation: bearer auth, page/per_page pagination with
// Link headers, {code, message, errors} error bodies.
package fakesc

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Domain is a stored domain.
type Domain struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	Email            string            `json:"email"`
	TTL              int               `json:"ttl"`
	DelegationStatus string            `json:"delegation_status"`
	Labels           map[string]string `json:"labels"`
	UnpublishDate    *time.Time        `json:"unpublish_date"`
	CreatedAt        time.Time         `json:"created_at"`
	UpdatedAt        time.Time         `json:"updated_at"`
}

// Record is a stored record.
type Record struct {
	ID        string    `json:"id"`
	DomainID  string    `json:"domain_id"`
	Name      string    `json:"name"`
	Type      string    `json:"type"`
	Data      *string   `json:"data"`
	TTL       *int      `json:"ttl"`
	Priority  *int      `json:"priority"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Nameservers are returned by delegation_data.
var Nameservers = []string{"ns1.fake-dns.net", "ns2.fake-dns.net"}

// Fake is the fake API.
type Fake struct {
	Token string

	mu      sync.Mutex
	seq     int
	domains map[string]*Domain
	records map[string][]*Record
	writes  []string

	// Fail, when set, may return a status to fail a request with.
	Fail func(r *http.Request) int
}

// New creates a fake accepting token.
func New(token string) *Fake {
	return &Fake{Token: token, domains: map[string]*Domain{}, records: map[string][]*Record{}}
}

// Start serves the fake. The client endpoint is URL + "/v1".
func (f *Fake) Start() *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/dns/domains", f.listDomains)
	mux.HandleFunc("POST /v1/dns/domains", f.createDomain)
	mux.HandleFunc("GET /v1/dns/domains/delegation_data", f.delegation)
	mux.HandleFunc("GET /v1/dns/domains/{id}", f.getDomain)
	mux.HandleFunc("DELETE /v1/dns/domains/{id}", f.deleteDomain)
	mux.HandleFunc("GET /v1/dns/domains/{id}/records", f.listRecords)
	mux.HandleFunc("POST /v1/dns/domains/{id}/records", f.createRecord)
	mux.HandleFunc("PUT /v1/dns/domains/{id}/records/{rid}", f.updateRecord)
	mux.HandleFunc("DELETE /v1/dns/domains/{id}/records/{rid}", f.deleteRecord)

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+f.Token {
			writeErr(w, 401, "UNAUTHORIZED", "Unauthorized", nil)
			return
		}
		if f.Fail != nil {
			if code := f.Fail(r); code != 0 {
				writeErr(w, code, "FAIL", "injected failure", nil)
				return
			}
		}
		if r.Method != http.MethodGet {
			f.mu.Lock()
			f.writes = append(f.writes, r.Method+" "+r.URL.Path)
			f.mu.Unlock()
		}
		mux.ServeHTTP(w, r)
	}))
}

// Writes returns the non-GET requests served so far and resets the log.
func (f *Fake) Writes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.writes
	f.writes = nil
	return w
}

// AddDomain stores a domain with the auto-created SOA and NS records.
func (f *Fake) AddDomain(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addDomain(name, "hostmaster@"+name, 3600).ID
}

// AddRecord stores a record as Servers.com would return it.
func (f *Fake) AddRecord(domainID, name, typ, data string, ttl int, prio *int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addRecord(domainID, name, typ, data, &ttl, prio)
}

// Records returns copies of a domain's records.
func (f *Fake) Records(domainID string) []Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Record, 0, len(f.records[domainID]))
	for _, r := range f.records[domainID] {
		out = append(out, *r)
	}
	return out
}

// DomainID returns the id of a domain by name.
func (f *Fake) DomainID(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.domains {
		if d.Name == name {
			return d.ID
		}
	}
	return ""
}

func (f *Fake) nextID() string {
	f.seq++
	return fmt.Sprintf("id%06d", f.seq)
}

func (f *Fake) addDomain(name, email string, ttl int) *Domain {
	now := time.Now().UTC().Truncate(time.Second)
	d := &Domain{ID: f.nextID(), Name: name, Email: email, TTL: ttl, DelegationStatus: "undelegated",
		Labels: map[string]string{}, CreatedAt: now, UpdatedAt: now}
	f.domains[d.ID] = d
	soa := fmt.Sprintf("%s. %s. 2025010101 10800 3600 604800 %d", Nameservers[0], strings.Replace(email, "@", ".", 1), ttl)
	f.addRecord(d.ID, "@", "SOA", soa, &ttl, nil)
	for _, ns := range Nameservers {
		f.addRecord(d.ID, "@", "NS", ns, &ttl, nil)
	}
	return d
}

func (f *Fake) addRecord(domainID, name, typ, data string, ttl, prio *int) *Record {
	now := time.Now().UTC().Truncate(time.Second)
	r := &Record{ID: f.nextID(), DomainID: domainID, Name: name, Type: typ, Data: &data, TTL: ttl, Priority: prio,
		CreatedAt: now, UpdatedAt: now}
	f.records[domainID] = append(f.records[domainID], r)
	return r
}

func page[T any](w http.ResponseWriter, r *http.Request, items []T) {
	perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	if perPage <= 0 {
		perPage = 20
	}
	if perPage > 100 {
		writeErr(w, 400, "BAD_REQUEST", "per_page must be <= 100", nil)
		return
	}
	p, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if p <= 0 {
		p = 1
	}
	start := min((p-1)*perPage, len(items))
	end := min(start+perPage, len(items))
	if end < len(items) {
		q := r.URL.Query()
		q.Set("page", strconv.Itoa(p+1))
		q.Set("per_page", strconv.Itoa(perPage))
		w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?%s>; rel="next"`, r.Host, r.URL.Path, q.Encode()))
	}
	w.Header().Set("X-Total", strconv.Itoa(len(items)))
	writeJSON(w, 200, items[start:end])
}

func (f *Fake) listDomains(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	pattern := r.URL.Query().Get("search_pattern")
	list := []Domain{}
	for _, d := range f.domains {
		if pattern == "" || strings.Contains(d.Name, pattern) {
			list = append(list, *d)
		}
	}
	f.mu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	page(w, r, list)
}

func (f *Fake) createDomain(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name  string `json:"name"`
		Email string `json:"email"`
		TTL   int    `json:"ttl"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	errs := map[string]string{}
	if in.Name == "" {
		errs["name"] = "must be filled"
	}
	if in.Email == "" {
		errs["email"] = "must be filled"
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.domains {
		if d.Name == in.Name {
			errs["name"] = "has already been taken"
		}
	}
	if len(errs) > 0 {
		writeErr(w, 422, "UNPROCESSABLE_ENTITY", "Validation failed", errs)
		return
	}
	if in.TTL == 0 {
		in.TTL = 3600
	}
	writeJSON(w, 201, f.addDomain(in.Name, in.Email, in.TTL))
}

func (f *Fake) delegation(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{"nameservers": Nameservers, "required_txt": "sc-verify=abc"})
}

func (f *Fake) getDomain(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.domains[r.PathValue("id")]
	if !ok {
		writeErr(w, 404, "NOT_FOUND", "Domain not found", nil)
		return
	}
	writeJSON(w, 200, d)
}

func (f *Fake) deleteDomain(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := r.PathValue("id")
	if _, ok := f.domains[id]; !ok {
		writeErr(w, 404, "NOT_FOUND", "Domain not found", nil)
		return
	}
	delete(f.domains, id)
	delete(f.records, id)
	w.WriteHeader(204)
}

func (f *Fake) listRecords(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	id := r.PathValue("id")
	if _, ok := f.domains[id]; !ok {
		f.mu.Unlock()
		writeErr(w, 404, "NOT_FOUND", "Domain not found", nil)
		return
	}
	list := []Record{}
	for _, rec := range f.records[id] {
		if t := r.URL.Query().Get("type"); t == "" || t == rec.Type {
			list = append(list, *rec)
		}
	}
	f.mu.Unlock()
	page(w, r, list)
}

var writable = map[string]bool{"A": true, "AAAA": true, "CNAME": true, "MX": true, "TXT": true, "NS": true, "SRV": true, "CAA": true, "ALIAS": true}

func (f *Fake) createRecord(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name     string `json:"name"`
		Type     string `json:"type"`
		Data     string `json:"data"`
		TTL      *int   `json:"ttl"`
		Priority *int   `json:"priority"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	f.mu.Lock()
	defer f.mu.Unlock()
	id := r.PathValue("id")
	if _, ok := f.domains[id]; !ok {
		writeErr(w, 404, "NOT_FOUND", "Domain not found", nil)
		return
	}
	errs := map[string]string{}
	if in.Name == "" {
		errs["name"] = "must be filled"
	}
	if in.Data == "" {
		errs["data"] = "must be filled"
	}
	if !writable[in.Type] {
		errs["type"] = "is not allowed"
	}
	for _, rec := range f.records[id] {
		if rec.Name == in.Name && (rec.Type == "CNAME") != (in.Type == "CNAME") {
			errs["name"] = "CNAME can't coexist with other records"
		}
	}
	if len(errs) > 0 {
		writeErr(w, 422, "UNPROCESSABLE_ENTITY", "Validation failed", errs)
		return
	}
	writeJSON(w, 201, f.addRecord(id, in.Name, in.Type, in.Data, in.TTL, in.Priority))
}

func (f *Fake) findRecord(r *http.Request) *Record {
	for _, rec := range f.records[r.PathValue("id")] {
		if rec.ID == r.PathValue("rid") {
			return rec
		}
	}
	return nil
}

func (f *Fake) updateRecord(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name     string `json:"name"`
		Data     string `json:"data"`
		TTL      *int   `json:"ttl"`
		Priority *int   `json:"priority"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.findRecord(r)
	if rec == nil {
		writeErr(w, 404, "NOT_FOUND", "Record not found", nil)
		return
	}
	if rec.Type == "SOA" || rec.Type == "PTR" {
		writeErr(w, 422, "UNPROCESSABLE_ENTITY", "Validation failed", map[string]string{"type": "can't be updated"})
		return
	}
	if in.Name != "" {
		rec.Name = in.Name
	}
	if in.Data != "" {
		d := in.Data
		rec.Data = &d
	}
	if in.TTL != nil {
		rec.TTL = in.TTL
	}
	if in.Priority != nil {
		rec.Priority = in.Priority
	}
	rec.UpdatedAt = time.Now().UTC().Truncate(time.Second)
	writeJSON(w, 200, rec)
}

func (f *Fake) deleteRecord(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := r.PathValue("id")
	list := f.records[id]
	for i, rec := range list {
		if rec.ID == r.PathValue("rid") {
			if rec.Type == "SOA" {
				writeErr(w, 422, "UNPROCESSABLE_ENTITY", "SOA can't be deleted", nil)
				return
			}
			f.records[id] = append(list[:i], list[i+1:]...)
			w.WriteHeader(204)
			return
		}
	}
	writeErr(w, 404, "NOT_FOUND", "Record not found", nil)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, errCode, msg string, errs map[string]string) {
	body := map[string]any{"code": errCode, "message": msg}
	if errs != nil {
		body["errors"] = errs
	}
	writeJSON(w, code, body)
}
