package vies

import (
	"sync"
	"time"
)

type cacheKey struct {
	country CountryCode
	num     string
}

// ttlCache is a bounded in-memory cache for CheckVATResponses. Entries expire
// after a fixed TTL; when full, expired entries are evicted first and an
// arbitrary entry is dropped if none have expired (cache misses are cheap —
// they cost one service request — so eviction order need not be smart).
type ttlCache struct {
	ttl time.Duration
	max int
	now func() time.Time

	mu      sync.Mutex
	entries map[cacheKey]cacheEntry
}

type cacheEntry struct {
	res     CheckVATResponse
	expires time.Time
}

func newTTLCache(ttl time.Duration, maxEntries int, now func() time.Time) *ttlCache {
	if ttl <= 0 || maxEntries <= 0 {
		return nil
	}
	return &ttlCache{
		ttl:     ttl,
		max:     maxEntries,
		now:     now,
		entries: make(map[cacheKey]cacheEntry),
	}
}

func (c *ttlCache) get(key cacheKey) (CheckVATResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return CheckVATResponse{}, false
	}
	if c.now().After(e.expires) {
		delete(c.entries, key)
		return CheckVATResponse{}, false
	}
	return e.res, true
}

func (c *ttlCache) set(key cacheKey, res CheckVATResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.max {
		c.evictLocked()
	}
	c.entries[key] = cacheEntry{res: res, expires: c.now().Add(c.ttl)}
}

// evictLocked frees at least one slot: all expired entries, or an arbitrary
// one if nothing has expired. Callers must hold mu.
func (c *ttlCache) evictLocked() {
	now := c.now()
	evicted := false
	for k, e := range c.entries {
		if now.After(e.expires) {
			delete(c.entries, k)
			evicted = true
		}
	}
	if !evicted {
		for k := range c.entries {
			delete(c.entries, k)
			break
		}
	}
}
