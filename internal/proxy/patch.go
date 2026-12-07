package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	serverscom "github.com/serverscom/serverscom-go-client/pkg"

	"github.com/serverscom/pdns-proxy/internal/convert"
	"github.com/serverscom/pdns-proxy/internal/pdns"
	"github.com/serverscom/pdns-proxy/internal/upstream"
)

// Servers.com has no rrsets and no transactions: a PowerDNS rrset is the set
// of records with the same name and type, and a PATCH becomes a list of
// record calls. The plan is computed and fully validated before the first
// call; calls run deletes first (so a CNAME can replace other types), then
// updates, then creates. If a call fails, the calls already made are undone.

type opKind int

const (
	opDelete opKind = iota
	opUpdate
	opCreate
)

type op struct {
	kind   opKind
	label  string // "www.example.com. IN A", for errors
	id     string // record to update or delete
	create serverscom.DNSRecordCreateInput
	update serverscom.DNSRecordUpdateInput
	prev   serverscom.DNSRecord // state before an update or delete
}

type plan struct {
	ops []op
}

type existing struct {
	rec     serverscom.DNSRecord
	content string
	ttl     int
}

type rrKey struct{ name, typ string }

func unprocessable(format string, args ...any) error {
	return echo.NewHTTPError(http.StatusUnprocessableEntity, fmt.Sprintf(format, args...))
}

// planChanges validates rrset changes against the zone's records and turns
// them into record operations. defaultChangeType applies when an rrset has no
// changetype (zone creation); for PATCH it is empty, so changetype is required.
func (s *Server) planChanges(zone string, d serverscom.DNSDomain, recs []serverscom.DNSRecord, patches []pdns.RRSetPatch, defaultChangeType string) (*plan, error) {
	current := map[rrKey][]existing{}
	for _, r := range recs {
		typ := strings.ToUpper(string(r.Type))
		k := rrKey{convert.FromUpstreamName(r.Name, zone), typ}
		current[k] = append(current[k], existing{
			rec:     r,
			content: convert.FromUpstream(typ, deref(r.Data), r.Priority),
			ttl:     effectiveTTL(r, d),
		})
	}

	// Types present per name after the change, for the CNAME check.
	final := map[string]map[string]bool{}
	for k := range current {
		if final[k.name] == nil {
			final[k.name] = map[string]bool{}
		}
		final[k.name][k.typ] = true
	}

	var deletes, updates, creates []op
	seen := map[rrKey]bool{}

	for _, p := range patches {
		typ := strings.ToUpper(strings.TrimSpace(p.Type))
		name, err := convert.RRSetName(p.Name, zone)
		if err != nil {
			return nil, unprocessable("RRset %s IN %s: %v", p.Name, typ, err)
		}
		label := name + " IN " + typ
		if typ == "" {
			return nil, unprocessable("RRset %s: type is missing", name)
		}
		ct := strings.ToUpper(strings.TrimSpace(p.ChangeType))
		if ct == "" {
			ct = defaultChangeType
		}
		k := rrKey{name, typ}
		if seen[k] {
			return nil, unprocessable("Duplicate RRset %s with changetype: %s", label, ct)
		}
		seen[k] = true

		if convert.ReadOnly[typ] {
			return nil, unprocessable("RRset %s: %s records are managed by Servers.com and cannot be changed through this API", label, typ)
		}
		if !convert.Writable[typ] {
			return nil, unprocessable("RRset %s: record type %s is not supported by Servers.com", label, typ)
		}

		have := current[k]
		var want []string
		ttl := -1 // keep the existing TTLs
		if p.TTL != nil {
			if *p.TTL < 0 {
				return nil, unprocessable("RRset %s: invalid TTL %d", label, *p.TTL)
			}
			ttl = *p.TTL
		}

		switch ct {
		case "DELETE":
		case "REPLACE":
			if p.Records == nil {
				// Comments-only change: Servers.com has no comments.
				continue
			}
			if want, err = parseRecords(label, typ, *p.Records); err != nil {
				return nil, err
			}
		case "EXTEND":
			add, err := parseRecords(label, typ, recordsOf(p))
			if err != nil {
				return nil, err
			}
			want = contents(have)
			for _, c := range add {
				if !contains(want, c) {
					want = append(want, c)
				}
			}
		case "PRUNE":
			drop, err := parseRecords(label, typ, recordsOf(p))
			if err != nil {
				return nil, err
			}
			for _, c := range contents(have) {
				if !contains(drop, c) {
					want = append(want, c)
				}
			}
		case "":
			return nil, unprocessable("RRset %s: changetype is missing", label)
		default:
			return nil, unprocessable("RRset %s: changetype '%s' is not supported", label, p.ChangeType)
		}

		if typ == "CNAME" && len(want) > 1 {
			return nil, unprocessable("RRset %s has more than one record", label)
		}
		if typ == "CNAME" && len(want) > 0 && name == zone {
			return nil, unprocessable("RRset %s: CNAME is not allowed at the zone apex, use ALIAS", label)
		}

		if final[name] == nil {
			final[name] = map[string]bool{}
		}
		final[name][typ] = len(want) > 0

		newTTL := ttl
		if newTTL < 0 {
			if len(have) > 0 {
				newTTL = have[0].ttl
			} else {
				newTTL = d.TTL
			}
		}
		del, upd, cre := s.diff(zone, name, typ, label, have, want, ttl, newTTL)
		deletes = append(deletes, del...)
		updates = append(updates, upd...)
		creates = append(creates, cre...)
	}

	for name, types := range final {
		if !types["CNAME"] {
			continue
		}
		for t, present := range types {
			if present && t != "CNAME" {
				return nil, unprocessable("RRset %s IN CNAME: Conflicts with pre-existing RRset of type %s", name, t)
			}
		}
	}

	return &plan{ops: append(append(deletes, updates...), creates...)}, nil
}

// diff computes the operations that turn have into want. ttl < 0 keeps the
// TTLs of kept records; newTTL is used for records that are added.
func (s *Server) diff(zone, name, typ, label string, have []existing, want []string, ttl, newTTL int) (del, upd, cre []op) {
	var removed []existing
	matched := map[string]bool{}
	for _, e := range have {
		if contains(want, e.content) && !matched[e.content] {
			matched[e.content] = true
			if ttl >= 0 && e.ttl != ttl {
				t := ttl
				upd = append(upd, op{kind: opUpdate, label: label, id: e.rec.ID, prev: e.rec,
					update: serverscom.DNSRecordUpdateInput{TTL: &t, Priority: e.rec.Priority}})
			}
			continue
		}
		removed = append(removed, e)
	}
	var added []string
	for _, c := range want {
		if !matched[c] {
			added = append(added, c)
		}
	}

	// Reuse records whose content changes instead of delete + create: fewer
	// calls, and the name never goes missing between the two.
	for len(removed) > 0 && len(added) > 0 {
		e := removed[0]
		u, _ := convert.ToUpstream(typ, added[0]) // validated in parseRecords
		t := newTTL
		upd = append(upd, op{kind: opUpdate, label: label, id: e.rec.ID, prev: e.rec,
			update: serverscom.DNSRecordUpdateInput{Data: u.Data, Priority: u.Priority, TTL: ttlPtr(t)}})
		removed, added = removed[1:], added[1:]
	}
	for _, e := range removed {
		del = append(del, op{kind: opDelete, label: label, id: e.rec.ID, prev: e.rec})
	}
	for _, c := range added {
		u, _ := convert.ToUpstream(typ, c)
		cre = append(cre, op{kind: opCreate, label: label, create: serverscom.DNSRecordCreateInput{
			Name:     convert.ToUpstreamName(name, zone, s.cfg.NameFormat),
			Type:     serverscom.DNSRecordType(typ),
			Data:     u.Data,
			Priority: u.Priority,
			TTL:      ttlPtr(newTTL),
		}})
	}
	return del, upd, cre
}

func ttlPtr(t int) *int {
	if t <= 0 {
		return nil // let Servers.com use the domain TTL
	}
	return &t
}

func parseRecords(label, typ string, recs []pdns.Record) ([]string, error) {
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		if r.Disabled {
			return nil, unprocessable("RRset %s: disabled records are not supported by Servers.com", label)
		}
		c, err := convert.Canonical(typ, r.Content)
		if err != nil {
			return nil, unprocessable("Record %s '%s': %v", label, r.Content, err)
		}
		if contains(out, c) {
			return nil, unprocessable("Duplicate record in RRset %s with content \"%s\"", label, c)
		}
		out = append(out, c)
	}
	return out, nil
}

func recordsOf(p pdns.RRSetPatch) []pdns.Record {
	if p.Records == nil {
		return nil
	}
	return *p.Records
}

func contents(es []existing) []string {
	out := make([]string, 0, len(es))
	for _, e := range es {
		if !contains(out, e.content) {
			out = append(out, e.content)
		}
	}
	return out
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// apply runs the plan; on failure it undoes the operations already applied.
func (s *Server) apply(ctx context.Context, sess session, domainID string, p *plan) error {
	type done struct {
		op        op
		createdID string
	}
	var applied []done

	for _, o := range p.ops {
		var err error
		var createdID string
		switch o.kind {
		case opDelete:
			err = sess.api.DeleteRecord(ctx, domainID, o.id)
		case opUpdate:
			err = sess.api.UpdateRecord(ctx, domainID, o.id, o.update)
		case opCreate:
			var r *serverscom.DNSRecord
			if r, err = sess.api.CreateRecord(ctx, domainID, o.create); err == nil {
				createdID = r.ID
			}
		}
		if err == nil {
			applied = append(applied, done{o, createdID})
			continue
		}

		// Undo with a context of its own: the request one may be expiring.
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		var rbErrs []error
		for i := len(applied) - 1; i >= 0; i-- {
			a := applied[i]
			var rbErr error
			switch a.op.kind {
			case opCreate:
				rbErr = sess.api.DeleteRecord(rbCtx, domainID, a.createdID)
			case opDelete:
				_, rbErr = sess.api.CreateRecord(rbCtx, domainID, serverscom.DNSRecordCreateInput{
					Name: a.op.prev.Name, Type: a.op.prev.Type, Data: deref(a.op.prev.Data),
					TTL: a.op.prev.TTL, Priority: a.op.prev.Priority,
				})
			case opUpdate:
				rbErr = sess.api.UpdateRecord(rbCtx, domainID, a.op.id, serverscom.DNSRecordUpdateInput{
					Data: deref(a.op.prev.Data), TTL: a.op.prev.TTL, Priority: a.op.prev.Priority,
				})
			}
			if rbErr != nil {
				rbErrs = append(rbErrs, rbErr)
			}
		}
		cancel()

		herr := s.upstreamError(err, "RRset "+o.label)
		if len(rbErrs) > 0 {
			s.log.Error("rollback incomplete, zone may be partially changed", "err", errors.Join(rbErrs...))
			var he *echo.HTTPError
			if errors.As(herr, &he) {
				he.Message = fmt.Sprintf("%v (rollback incomplete: %d of %d earlier changes could not be undone)", he.Message, len(rbErrs), len(applied))
			}
		} else if len(applied) > 0 {
			s.log.Warn("change failed and was rolled back", "rrset", o.label, "undone", len(applied), "status", upstream.StatusOf(err))
		}
		return herr
	}
	return nil
}
