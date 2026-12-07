// Package upstream wraps the Servers.com Go client: a client per token,
// retries and error classification.
package upstream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	serverscom "github.com/serverscom/serverscom-go-client/pkg"
)

// DefaultBaseURL is the Servers.com public API endpoint.
const DefaultBaseURL = "https://api.servers.com/v1"

const perPage = 100

// TokenKey returns a stable non-reversible key for a token, used to scope
// caches without keeping the token itself as a map key in logs or dumps.
func TokenKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:16])
}

// Pool keeps one Servers.com client per token so connections are reused.
type Pool struct {
	baseURL   string
	userAgent string
	idle      time.Duration

	mu      sync.Mutex
	clients map[string]*pooled
}

type pooled struct {
	dns  serverscom.DNSService
	used time.Time
}

// NewPool creates a pool. Clients unused for longer than idle are dropped.
func NewPool(baseURL, userAgent string, idle time.Duration) *Pool {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	if idle <= 0 {
		idle = 15 * time.Minute
	}
	return &Pool{
		baseURL:   strings.TrimRight(baseURL, "/"),
		userAgent: userAgent,
		idle:      idle,
		clients:   map[string]*pooled{},
	}
}

// DNS returns the DNS service of the client bound to token.
func (p *Pool) DNS(token string) serverscom.DNSService {
	key := TokenKey(token)
	now := time.Now()

	p.mu.Lock()
	defer p.mu.Unlock()

	if c, ok := p.clients[key]; ok {
		c.used = now
		return c.dns
	}
	for k, c := range p.clients {
		if now.Sub(c.used) > p.idle {
			delete(p.clients, k)
		}
	}
	cli := serverscom.NewClientWithEndpoint(token, p.baseURL)
	cli.SetupUserAgent(p.userAgent)
	p.clients[key] = &pooled{dns: cli.DNS, used: now}
	return cli.DNS
}

// Retrier retries transient Servers.com failures.
type Retrier struct {
	Attempts int
	Backoff  time.Duration
}

// Do runs fn and retries on rate limiting and gateway errors. Network errors
// are retried only for idempotent calls, since a POST may have been applied.
func (r Retrier) Do(ctx context.Context, idempotent bool, fn func(ctx context.Context) error) error {
	attempts := max(r.Attempts, 1)
	backoff := r.Backoff
	if backoff <= 0 {
		backoff = 300 * time.Millisecond
	}
	var err error
	for i := 0; i < attempts; i++ {
		if err = fn(ctx); err == nil || !retryable(err, idempotent) || i == attempts-1 {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(backoff << i):
		}
	}
	return err
}

func retryable(err error, idempotent bool) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	switch StatusOf(err) {
	case 429:
		return true
	case 502, 503, 504:
		return idempotent
	case 0:
		return idempotent && strings.HasPrefix(err.Error(), "Client request error")
	}
	return false
}

// StatusOf returns the HTTP status Servers.com answered with, or 0 when the
// request did not get a response.
func StatusOf(err error) int {
	var (
		bad   *serverscom.BadRequestError
		unau  *serverscom.UnauthorizedError
		forb  *serverscom.ForbiddenError
		nf    *serverscom.NotFoundError
		conf  *serverscom.ConflictError
		unpr  *serverscom.UnprocessableEntityError
		inter *serverscom.InternalServerError
		parse *serverscom.ParsingError
	)
	switch {
	case errors.As(err, &bad):
		return bad.StatusCode
	case errors.As(err, &unau):
		return unau.StatusCode
	case errors.As(err, &forb):
		return forb.StatusCode
	case errors.As(err, &nf):
		return nf.StatusCode
	case errors.As(err, &conf):
		return conf.StatusCode
	case errors.As(err, &unpr):
		return unpr.StatusCode
	case errors.As(err, &inter):
		return inter.StatusCode
	case errors.As(err, &parse):
		return parse.StatusCode
	}
	// The client reports other codes as plain errors.
	var code int
	if err != nil {
		if _, scanErr := fmt.Sscanf(err.Error(), "Unexpected response code: %d", &code); scanErr == nil {
			return code
		}
	}
	return 0
}

// Message returns a client-safe description of a Servers.com error.
func Message(err error) string {
	var unpr *serverscom.UnprocessableEntityError
	if errors.As(err, &unpr) {
		msg := unpr.Message
		if len(unpr.Errors) > 0 {
			keys := make([]string, 0, len(unpr.Errors))
			for k := range unpr.Errors {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				parts = append(parts, k+" "+unpr.Errors[k])
			}
			msg += ": " + strings.Join(parts, "; ")
		}
		return msg
	}
	var (
		bad  *serverscom.BadRequestError
		nf   *serverscom.NotFoundError
		conf *serverscom.ConflictError
		forb *serverscom.ForbiddenError
	)
	switch {
	case errors.As(err, &bad):
		return bad.Message
	case errors.As(err, &nf):
		return nf.Message
	case errors.As(err, &conf):
		return conf.Message
	case errors.As(err, &forb):
		return forb.Message
	}
	return ""
}

// API is the set of Servers.com DNS calls the proxy needs, with retries.
type API struct {
	DNS   serverscom.DNSService
	Retry Retrier
}

// ListDomains lists all domains, optionally filtered by a name pattern.
func (a API) ListDomains(ctx context.Context, searchPattern string) ([]serverscom.DNSDomain, error) {
	var out []serverscom.DNSDomain
	err := a.Retry.Do(ctx, true, func(ctx context.Context) error {
		col := a.DNS.Collection().SetPerPage(perPage)
		if searchPattern != "" {
			col = col.SetParam("search_pattern", searchPattern)
		}
		var err error
		out, err = col.Collect(ctx)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list domains: %w", err)
	}
	return out, nil
}

// FindDomain returns the domain with the exact name (no trailing dot), or nil.
func (a API) FindDomain(ctx context.Context, name string) (*serverscom.DNSDomain, error) {
	list, err := a.ListDomains(ctx, name)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if strings.EqualFold(strings.TrimSuffix(list[i].Name, "."), name) {
			return &list[i], nil
		}
	}
	return nil, nil
}

// ListRecords lists all records of a domain.
func (a API) ListRecords(ctx context.Context, domainID string) ([]serverscom.DNSRecord, error) {
	var out []serverscom.DNSRecord
	err := a.Retry.Do(ctx, true, func(ctx context.Context) error {
		var err error
		out, err = a.DNS.Records(domainID).SetPerPage(perPage).Collect(ctx)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list records: %w", err)
	}
	return out, nil
}

// CreateDomain creates a domain.
func (a API) CreateDomain(ctx context.Context, in serverscom.DNSDomainCreateInput) (*serverscom.DNSDomain, error) {
	var out *serverscom.DNSDomain
	err := a.Retry.Do(ctx, false, func(ctx context.Context) error {
		var err error
		out, err = a.DNS.CreateDomain(ctx, in)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("create domain: %w", err)
	}
	return out, nil
}

// DeleteDomain deletes a domain.
func (a API) DeleteDomain(ctx context.Context, id string) error {
	err := a.Retry.Do(ctx, true, func(ctx context.Context) error { return a.DNS.DeleteDomain(ctx, id) })
	if err != nil {
		return fmt.Errorf("delete domain: %w", err)
	}
	return nil
}

// DelegationData returns the Servers.com name servers.
func (a API) DelegationData(ctx context.Context) (*serverscom.DNSDomainDelegationData, error) {
	var out *serverscom.DNSDomainDelegationData
	err := a.Retry.Do(ctx, true, func(ctx context.Context) error {
		var err error
		out, err = a.DNS.GetDelegationData(ctx)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("get delegation data: %w", err)
	}
	return out, nil
}

// CreateRecord creates a record.
func (a API) CreateRecord(ctx context.Context, domainID string, in serverscom.DNSRecordCreateInput) (*serverscom.DNSRecord, error) {
	var out *serverscom.DNSRecord
	err := a.Retry.Do(ctx, false, func(ctx context.Context) error {
		var err error
		out, err = a.DNS.CreateRecord(ctx, domainID, in)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("create record: %w", err)
	}
	return out, nil
}

// UpdateRecord updates a record.
func (a API) UpdateRecord(ctx context.Context, domainID, id string, in serverscom.DNSRecordUpdateInput) error {
	err := a.Retry.Do(ctx, true, func(ctx context.Context) error {
		_, err := a.DNS.UpdateRecord(ctx, domainID, id, in)
		return err
	})
	if err != nil {
		return fmt.Errorf("update record: %w", err)
	}
	return nil
}

// DeleteRecord deletes a record. A record that is already gone is not an error.
func (a API) DeleteRecord(ctx context.Context, domainID, id string) error {
	err := a.Retry.Do(ctx, true, func(ctx context.Context) error { return a.DNS.DeleteRecord(ctx, domainID, id) })
	if err != nil && StatusOf(err) != 404 {
		return fmt.Errorf("delete record: %w", err)
	}
	return nil
}
