package dnsfwd

import (
	"container/list"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// CacheConfig bounds the cache (host-wide, rfc GHA-018 §4.3).
type CacheConfig struct {
	MaxEntries  int
	MinTTL      time.Duration
	MaxTTL      time.Duration
	NegativeTTL time.Duration // cap for NXDOMAIN/NODATA (RFC 2308)
	ServeStale  time.Duration // expired entries answer upstream failures this long (0 = never)
}

// entry is one cached answer.
type entry struct {
	k       key
	a       *answer
	stored  time.Time
	expires time.Time
}

// cache is an LRU of answers. Expired entries are kept until serveStale
// passes (then dropped) so they can answer while the upstreams fail.
type cache struct {
	cfg CacheConfig
	now func() time.Time

	mu  sync.Mutex
	lru *list.List // front = most recently used
	idx map[key]*list.Element

	onEvict func() // an unexpired entry pushed out by the LRU bound (metrics)
}

func newCache(cfg CacheConfig, now func() time.Time) *cache {
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = 50000
	}
	return &cache{cfg: cfg, now: now, lru: list.New(), idx: map[key]*list.Element{}}
}

// lookup returns a fresh answer (TTLs reduced by its age), or the expired
// entry within serveStale as stale.
func (c *cache) lookup(k key) (fresh *answer, stale *answer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.idx[k]
	if !ok {
		return nil, nil
	}
	e := el.Value.(*entry)
	now := c.now()
	if now.Before(e.expires) {
		c.lru.MoveToFront(el)
		return e.a.withTTL(elapsedTTL(now.Sub(e.stored))), nil
	}
	if c.cfg.ServeStale > 0 && now.Before(e.expires.Add(c.cfg.ServeStale)) {
		return nil, e.a.withTTL(fixedTTL(staleTTL))
	}
	c.removeLocked(el)
	return nil, nil
}

// store caches a, for as long as its TTL allows (SERVFAIL and other errors
// are never cached).
func (c *cache) store(k key, a *answer) {
	ttl, ok := c.ttlOf(a)
	if !ok || ttl <= 0 {
		return
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.idx[k]; ok {
		c.removeLocked(el)
	}
	c.idx[k] = c.lru.PushFront(&entry{k: k, a: a, stored: now, expires: now.Add(ttl)})
	for c.lru.Len() > c.cfg.MaxEntries {
		old := c.lru.Back()
		if c.onEvict != nil && now.Before(old.Value.(*entry).expires) {
			c.onEvict()
		}
		c.removeLocked(old)
	}
}

func (c *cache) removeLocked(el *list.Element) {
	delete(c.idx, el.Value.(*entry).k)
	c.lru.Remove(el)
}

// flush drops everything (upstream set changed).
func (c *cache) flush() {
	c.mu.Lock()
	c.lru.Init()
	c.idx = map[key]*list.Element{}
	c.mu.Unlock()
}

// capacity is the configured bound (metrics).
func (c *cache) capacity() int { return c.cfg.MaxEntries }

// len is the number of entries (metrics).
func (c *cache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lru.Len()
}

// ttlOf: positive answers live for their smallest TTL, clamped to
// [MinTTL, MaxTTL]; NXDOMAIN and NODATA for the SOA minimum (RFC 2308),
// capped at NegativeTTL. Other rcodes are not cached.
func (c *cache) ttlOf(a *answer) (time.Duration, bool) {
	switch {
	case a.rcode == dnsmessage.RCodeSuccess && len(a.answers) > 0:
		return clamp(minTTL(a.answers), c.cfg.MinTTL, c.cfg.MaxTTL), true
	case a.rcode == dnsmessage.RCodeSuccess || a.rcode == dnsmessage.RCodeNameError:
		neg, ok := soaMinimum(a.authorities)
		if !ok {
			return 0, false // no SOA: don't guess how long the name is absent
		}
		if c.cfg.NegativeTTL > 0 && neg > c.cfg.NegativeTTL {
			neg = c.cfg.NegativeTTL
		}
		return neg, true
	}
	return 0, false
}

func minTTL(rs []dnsmessage.Resource) time.Duration {
	m := rs[0].Header.TTL
	for _, r := range rs[1:] {
		m = min(m, r.Header.TTL)
	}
	return time.Duration(m) * time.Second
}

// soaMinimum is min(SOA TTL, SOA minimum) of the authority section.
func soaMinimum(rs []dnsmessage.Resource) (time.Duration, bool) {
	for _, r := range rs {
		if soa, ok := r.Body.(*dnsmessage.SOAResource); ok {
			return time.Duration(min(r.Header.TTL, soa.MinTTL)) * time.Second, true
		}
	}
	return 0, false
}

func clamp(v, lo, hi time.Duration) time.Duration {
	if v < lo {
		v = lo
	}
	if hi > 0 && v > hi {
		v = hi
	}
	return v
}
