package cache

import (
	"context"
	"sync"
	"time"

	"github.com/tweag/credential-helper/api"
)

type MemCache struct {
	cache map[string]api.CachableGetCredentialsResponse
	mux   sync.RWMutex
}

func NewMemCache() api.Cache {
	return &MemCache{
		cache: make(map[string]api.CachableGetCredentialsResponse),
	}
}

// Retrieve returns the cached response for the given key.
// Expired entries are treated as a cache miss and are removed, so that no
// later read can observe them. The write lock is taken (not the read lock)
// because an expired read mutates the cache.
func (c *MemCache) Retrieve(ctx context.Context, cacheKey string) (api.GetCredentialsResponse, error) {
	c.mux.Lock()
	defer c.mux.Unlock()

	cacheValue, ok := c.cache[cacheKey]
	if !ok {
		return api.GetCredentialsResponse{}, api.CacheMiss
	}
	if expired(cacheValue.Response.Expires, time.Now()) {
		delete(c.cache, cacheKey)
		return api.GetCredentialsResponse{}, api.CacheMiss
	}
	return cacheValue.Response, nil
}

// Store stores the given response under its cache key.
// If an entry for the same key already exists, the entry with the later
// expiry wins: a response that was generated earlier (and therefore expires
// earlier) must not overwrite a newer one, even if it arrives later due to
// concurrent clients racing to store the same key. Entries with equal expiry
// are considered equally fresh and the last write wins.
func (c *MemCache) Store(ctx context.Context, cacheValue api.CachableGetCredentialsResponse) error {
	if len(cacheValue.CacheKey) == 0 || len(cacheValue.Response.Expires) == 0 {
		return nil
	}

	c.mux.Lock()
	defer c.mux.Unlock()
	if existing, ok := c.cache[cacheValue.CacheKey]; ok {
		if expiryAfter(existing.Response.Expires, cacheValue.Response.Expires) {
			// the cached entry is strictly newer; reject the stale write
			return nil
		}
	}
	c.cache[cacheValue.CacheKey] = cacheValue
	return nil
}

// Prune removes all expired entries. It takes the same lock as Retrieve and
// Store, so a concurrent read can never observe an entry that Prune has
// deleted, and a concurrent write of a still-valid entry is never lost.
func (c *MemCache) Prune(_ context.Context) error {
	c.mux.Lock()
	defer c.mux.Unlock()

	now := time.Now()
	for key, cacheValue := range c.cache {
		if expired(cacheValue.Response.Expires, now) {
			delete(c.cache, key)
		}
	}
	return nil
}

// expired reports whether the given RFC3339 expiry timestamp is in the past.
// Entries with unparseable timestamps are considered expired.
func expired(expires string, now time.Time) bool {
	ts, err := time.Parse(time.RFC3339, expires)
	if err != nil {
		return true
	}
	return !ts.After(now)
}

// expiryAfter reports whether expiry a is strictly later than expiry b.
// Unparseable timestamps sort before all valid ones.
func expiryAfter(a, b string) bool {
	ta, errA := time.Parse(time.RFC3339, a)
	tb, errB := time.Parse(time.RFC3339, b)
	if errA != nil {
		ta = time.Time{}
	}
	if errB != nil {
		tb = time.Time{}
	}
	return ta.After(tb)
}
