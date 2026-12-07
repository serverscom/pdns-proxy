package proxy

import (
	"sync"
	"time"

	serverscom "github.com/serverscom/serverscom-go-client/pkg"
)

// zoneCache maps (token, zone name) to the Servers.com domain, so a PDNS
// zone name does not cost a domain search on every request.
type zoneCache struct {
	ttl time.Duration

	mu      sync.Mutex
	entries map[string]zoneEntry
}

type zoneEntry struct {
	domain  serverscom.DNSDomain
	expires time.Time
}

func newZoneCache(ttl time.Duration) *zoneCache {
	return &zoneCache{ttl: ttl, entries: map[string]zoneEntry{}}
}

func (c *zoneCache) get(key string) (serverscom.DNSDomain, bool) {
	if c.ttl <= 0 {
		return serverscom.DNSDomain{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || time.Now().After(e.expires) {
		delete(c.entries, key)
		return serverscom.DNSDomain{}, false
	}
	return e.domain, true
}

func (c *zoneCache) put(key string, d serverscom.DNSDomain) {
	if c.ttl <= 0 {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) > 10000 {
		for k, e := range c.entries {
			if now.After(e.expires) {
				delete(c.entries, k)
			}
		}
	}
	c.entries[key] = zoneEntry{domain: d, expires: now.Add(c.ttl)}
}

func (c *zoneCache) drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, key)
}

// keyedMutex serializes changes to one zone within this process, so two
// concurrent PATCHes do not compute their diffs from the same snapshot.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*refLock
}

type refLock struct {
	sync.Mutex
	refs int
}

func newKeyedMutex() *keyedMutex { return &keyedMutex{locks: map[string]*refLock{}} }

func (k *keyedMutex) lock(key string) func() {
	k.mu.Lock()
	l, ok := k.locks[key]
	if !ok {
		l = &refLock{}
		k.locks[key] = l
	}
	l.refs++
	k.mu.Unlock()

	l.Lock()
	return func() {
		l.Unlock()
		k.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
}

// nameserverCache keeps the Servers.com name servers (the same for everyone).
type nameserverCache struct {
	ttl time.Duration

	mu      sync.Mutex
	ns      []string
	expires time.Time
}

func (c *nameserverCache) get() ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ns == nil || time.Now().After(c.expires) {
		return nil, false
	}
	return c.ns, true
}

func (c *nameserverCache) put(ns []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ns = ns
	c.expires = time.Now().Add(c.ttl)
}
