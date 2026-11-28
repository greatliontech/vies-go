package vies

import (
	"testing"
	"time"
)

func TestNewTTLCacheRejectsNonPositiveConfig(t *testing.T) {
	now := time.Now
	for _, tt := range []struct {
		ttl time.Duration
		max int
	}{
		{0, 10},
		{-time.Hour, 10},
		{time.Hour, 0},
		{time.Hour, -1},
	} {
		if c := newTTLCache(tt.ttl, tt.max, now); c != nil {
			t.Errorf("newTTLCache(%v, %d) = %v, want nil (cache disabled)", tt.ttl, tt.max, c)
		}
	}
	if c := newTTLCache(time.Hour, 1, now); c == nil {
		t.Error("newTTLCache(1h, 1) = nil, want a cache")
	}
}

func TestCacheEvictsAllExpiredBeforeArbitrary(t *testing.T) {
	now := time.Now()
	var mu = &now
	clock := func() time.Time { return *mu }
	c := newTTLCache(time.Minute, 3, clock)
	ka := cacheKey{country: BE, num: "a"}
	kb := cacheKey{country: BE, num: "b"}
	kc := cacheKey{country: BE, num: "c"}
	kd := cacheKey{country: BE, num: "d"}
	c.set(ka, CheckVATResponse{VATNumber: "a"})
	c.set(kb, CheckVATResponse{VATNumber: "b"})
	now = now.Add(2 * time.Minute) // a and b expire
	c.set(kc, CheckVATResponse{VATNumber: "c"})
	c.set(kd, CheckVATResponse{VATNumber: "d"}) // hits the cap: both expired entries must go
	// Inspect the map directly: get() expires entries lazily and would mask
	// an eviction pass that stopped after the first expired entry.
	if len(c.entries) != 2 {
		t.Errorf("cache holds %d entries after capped set, want 2 (all expired evicted)", len(c.entries))
	}
	if _, ok := c.get(ka); ok {
		t.Error("expired entry a still served")
	}
	if _, ok := c.get(kb); ok {
		t.Error("expired entry b still served")
	}
	for _, k := range []cacheKey{kc, kd} {
		if _, ok := c.get(k); !ok {
			t.Errorf("live entry %+v was evicted while expired entries existed", k)
		}
	}
}

func TestCacheOverwriteAtCapacityEvictsNothing(t *testing.T) {
	now := time.Now()
	c := newTTLCache(time.Minute, 2, func() time.Time { return now })
	ka := cacheKey{country: BE, num: "a"}
	kb := cacheKey{country: BE, num: "b"}
	c.set(ka, CheckVATResponse{VATNumber: "a"})
	c.set(kb, CheckVATResponse{VATNumber: "b"})
	c.set(ka, CheckVATResponse{VATNumber: "a2"}) // overwrite, not growth
	if len(c.entries) != 2 {
		t.Fatalf("cache holds %d entries, want 2", len(c.entries))
	}
	res, ok := c.get(ka)
	if !ok || res.VATNumber != "a2" {
		t.Errorf("get(a) = %+v/%v, want the overwritten value", res, ok)
	}
	if _, ok := c.get(kb); !ok {
		t.Error("b was evicted by an overwrite of an existing key")
	}
}

func TestCacheKeyIsolatesCountries(t *testing.T) {
	now := time.Now()
	c := newTTLCache(time.Minute, 10, func() time.Time { return now })
	c.set(cacheKey{country: BE, num: "123456789"}, CheckVATResponse{CountryCode: "BE", Valid: true})
	c.set(cacheKey{country: NL, num: "123456789"}, CheckVATResponse{CountryCode: "NL", Valid: false})

	beRes, ok := c.get(cacheKey{country: BE, num: "123456789"})
	if !ok || !beRes.Valid || beRes.CountryCode != "BE" {
		t.Fatalf("BE lookup = %+v/%v", beRes, ok)
	}
	nlRes, ok := c.get(cacheKey{country: NL, num: "123456789"})
	if !ok || nlRes.Valid || nlRes.CountryCode != "NL" {
		t.Fatalf("NL lookup = %+v/%v", nlRes, ok)
	}
}
