// Package pdns holds the PowerDNS Authoritative HTTP API (v1) data types the
// proxy speaks to its clients.
package pdns

// APIVersion is an element of GET /api.
type APIVersion struct {
	URL     string `json:"url"`
	Version int    `json:"version"`
}

// Server is a PowerDNS server object.
type Server struct {
	Type       string `json:"type"`
	ID         string `json:"id"`
	DaemonType string `json:"daemon_type"`
	Version    string `json:"version"`
	URL        string `json:"url"`
	ConfigURL  string `json:"config_url"`
	ZonesURL   string `json:"zones_url"`
}

// Zone is a PowerDNS zone object.
type Zone struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Type             string   `json:"type"`
	URL              string   `json:"url"`
	Kind             string   `json:"kind"`
	RRSets           *[]RRSet `json:"rrsets,omitempty"`
	Serial           uint32   `json:"serial"`
	NotifiedSerial   uint32   `json:"notified_serial"`
	EditedSerial     uint32   `json:"edited_serial"`
	Masters          []string `json:"masters"`
	DNSSEC           bool     `json:"dnssec"`
	NSEC3Param       string   `json:"nsec3param"`
	NSEC3Narrow      bool     `json:"nsec3narrow"`
	Presigned        bool     `json:"presigned"`
	SOAEdit          string   `json:"soa_edit"`
	SOAEditAPI       string   `json:"soa_edit_api"`
	APIRectify       bool     `json:"api_rectify"`
	Catalog          string   `json:"catalog"`
	Account          string   `json:"account"`
	MasterTSIGKeyIDs []string `json:"master_tsig_key_ids"`
	SlaveTSIGKeyIDs  []string `json:"slave_tsig_key_ids"`
	Nameservers      []string `json:"nameservers,omitempty"`
}

// RRSet is an rrset as returned by the API.
type RRSet struct {
	Name     string    `json:"name"`
	Type     string    `json:"type"`
	TTL      int       `json:"ttl"`
	Records  []Record  `json:"records"`
	Comments []Comment `json:"comments"`
}

// Record is a single record of an rrset.
type Record struct {
	Content  string `json:"content"`
	Disabled bool   `json:"disabled"`
}

// Comment is an rrset comment.
type Comment struct {
	Content    string `json:"content"`
	Account    string `json:"account"`
	ModifiedAt int64  `json:"modified_at"`
}

// RRSetPatch is an rrset in a PATCH or zone creation request. Pointers tell
// an absent field from an empty one.
type RRSetPatch struct {
	Name       string     `json:"name"`
	Type       string     `json:"type"`
	TTL        *int       `json:"ttl,omitempty"`
	ChangeType string     `json:"changetype,omitempty"`
	Records    *[]Record  `json:"records,omitempty"`
	Comments   *[]Comment `json:"comments,omitempty"`
}

// ZonePatch is the body of PATCH /zones/{zone_id}.
type ZonePatch struct {
	RRSets []RRSetPatch `json:"rrsets"`
}

// ZoneCreate is the body of POST /zones.
type ZoneCreate struct {
	Name        string       `json:"name"`
	Kind        string       `json:"kind"`
	Nameservers []string     `json:"nameservers"`
	Masters     []string     `json:"masters"`
	RRSets      []RRSetPatch `json:"rrsets"`
	Account     string       `json:"account"`
	DNSSEC      bool         `json:"dnssec"`
	SOAEditAPI  string       `json:"soa_edit_api"`
	Catalog     string       `json:"catalog"`
}

// ZoneUpdate is the body of PUT /zones/{zone_id}.
type ZoneUpdate struct {
	Kind    string   `json:"kind"`
	Masters []string `json:"masters"`
	Account *string  `json:"account"`
	DNSSEC  bool     `json:"dnssec"`
}

// SearchResult is an element of GET /search-data.
type SearchResult struct {
	Content    string `json:"content,omitempty"`
	Disabled   bool   `json:"disabled"`
	Name       string `json:"name"`
	ObjectType string `json:"object_type"`
	ZoneID     string `json:"zone_id"`
	Zone       string `json:"zone,omitempty"`
	Type       string `json:"type,omitempty"`
	TTL        int    `json:"ttl,omitempty"`
}

// Metadata is a zone metadata object.
type Metadata struct {
	Type     string   `json:"type"`
	Kind     string   `json:"kind"`
	Metadata []string `json:"metadata"`
}

// Error is the PowerDNS error body.
type Error struct {
	Error  string   `json:"error"`
	Errors []string `json:"errors,omitempty"`
}
