package http

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// IPWhiteList contains white list information for rate limiting.
type IPWhiteList struct {
	addresses map[string]*netip.Addr
	networks  []*netip.Prefix
	allowAny  bool
}

// NewIPWhiteList builds a new IPWhiteList from the list of IPs.
func NewIPWhiteList(ipList []string) (*IPWhiteList, error) {
	addresses := make(map[string]*netip.Addr)
	networks := make([]*netip.Prefix, 0)
	var allowAny bool
	for _, ip := range ipList {
		ip := strings.TrimSpace(ip)
		if ip == "" {
			continue
		}
		if strings.HasPrefix(ip, "0.0.0.0") {
			allowAny = true
		}
		network, err := netip.ParsePrefix(ip)
		if err != nil {
			ipAddr, err := netip.ParseAddr(ip)
			if err != nil {
				return nil, fmt.Errorf("failed to parse IP address %s: %w", ip, err)
			}
			addresses[ip] = &ipAddr
		} else {
			networks = append(networks, &network)
		}
	}

	// return the IP white list
	return &IPWhiteList{
		addresses: addresses,
		networks:  networks,
		allowAny:  allowAny,
	}, nil
}

// isAllowed checks if the IP is in the white list.
func (wl *IPWhiteList) isAllowed(ip string) bool {
	if wl.allowAny {
		return true
	}
	ipAddr, err := netip.ParseAddr(ip)
	if err != nil {
		slog.Warn("Invalid client ip", "ip", ip, "err", err)
		return false
	}
	_, ok := wl.addresses[ip]
	if ok {
		return true
	}

	for _, network := range wl.networks {
		if network.Contains(ipAddr) {
			return true
		}
	}

	return false
}

const (
	// DefaultIdleTTL is the default time a per-IP bucket may stay idle
	// before it is eligible for reclamation.
	DefaultIdleTTL = 5 * time.Minute
	// DefaultSweepInterval is the default interval between idle sweeps.
	DefaultSweepInterval = 30 * time.Second
)

// IPAddress represents an IP address string.
type IPAddress string

// bucket is a per-IP token bucket with eviction bookkeeping.
type bucket struct {
	// limiter is the underlying token bucket.
	limiter *rate.Limiter
	// lastUsed is the timestamp of the most recent acquire/release.
	lastUsed time.Time
	// inUse is the number of outstanding request leases referencing this
	// bucket. A bucket with inUse > 0 is never reclaimed.
	inUse int
}

// Lease is a reference to a per-IP bucket held for the duration of one
// request. While a lease is outstanding the bucket is pinned against idle
// reclamation. The caller must call Release exactly once.
type Lease struct {
	bucket  *bucket
	release func()
	once    sync.Once
}

// Allow reports whether the bucket has a token available for one request.
func (l *Lease) Allow() bool {
	return l.bucket.limiter.Allow()
}

// Limiter returns the underlying token bucket.
func (l *Lease) Limiter() *rate.Limiter {
	return l.bucket.limiter
}

// Release returns the lease and refreshes the bucket's last-used timestamp.
// It is safe to call Release multiple times.
func (l *Lease) Release() {
	l.once.Do(l.release)
}

// RateLimiterOption configures an IPRateLimiter.
type RateLimiterOption func(*IPRateLimiter)

// WithIdleTTL sets the idle eviction time-to-live. A non-positive value
// disables idle reclamation.
func WithIdleTTL(ttl time.Duration) RateLimiterOption {
	return func(l *IPRateLimiter) {
		l.idleTTL = ttl
	}
}

// WithClock injects the clock used for last-used timestamps and sweep
// cutoff calculations. It is intended for deterministic tests.
func WithClock(now func() time.Time) RateLimiterOption {
	return func(l *IPRateLimiter) {
		if now != nil {
			l.now = now
		}
	}
}

// IPRateLimiter maintains a token bucket per source IP and reclaims buckets
// that have been idle for longer than the configured TTL.
type IPRateLimiter struct {
	mu      sync.Mutex
	buckets map[IPAddress]*bucket
	tps     rate.Limit
	size    int
	idleTTL time.Duration
	now     func() time.Time
}

// NewIPRateLimiter returns a new IPRateLimiter.
func NewIPRateLimiter(tps rate.Limit, size int, opts ...RateLimiterOption) *IPRateLimiter {
	ipLimiter := &IPRateLimiter{
		buckets: make(map[IPAddress]*bucket),
		tps:     tps,
		size:    size,
		idleTTL: DefaultIdleTTL,
		now:     time.Now,
	}
	for _, opt := range opts {
		opt(ipLimiter)
	}

	return ipLimiter
}

// Acquire returns a lease for the bucket of ipAddr, creating a new bucket
// if the IP has none (for example after its previous bucket was reclaimed).
// The lease pins the bucket against eviction until Release is called.
func (ipLimiter *IPRateLimiter) Acquire(ipAddr string) *Lease {
	key := IPAddress(ipAddr)

	ipLimiter.mu.Lock()
	b, exists := ipLimiter.buckets[key]
	if !exists {
		b = &bucket{
			limiter:  rate.NewLimiter(ipLimiter.tps, ipLimiter.size),
			lastUsed: ipLimiter.now(),
		}
		ipLimiter.buckets[key] = b
	}
	b.inUse++
	b.lastUsed = ipLimiter.now()
	ipLimiter.mu.Unlock()

	lease := &Lease{bucket: b}
	lease.release = func() {
		ipLimiter.mu.Lock()
		b.inUse--
		if b.inUse < 0 {
			// A release without a matching acquire is a programming error;
			// keep the counter non-negative so sweep logic stays sane.
			b.inUse = 0
		}
		b.lastUsed = ipLimiter.now()
		ipLimiter.mu.Unlock()
	}

	return lease
}

// Sweep reclaims buckets that have been idle for at least idleTTL and are
// not currently leased by a request. It returns the number of removed
// buckets. Buckets in use by concurrent requests are always retained.
func (ipLimiter *IPRateLimiter) Sweep() int {
	ipLimiter.mu.Lock()
	defer ipLimiter.mu.Unlock()

	if ipLimiter.idleTTL <= 0 {
		return 0
	}
	cutoff := ipLimiter.now().Add(-ipLimiter.idleTTL)

	removed := 0
	for key, b := range ipLimiter.buckets {
		if b.inUse == 0 && !b.lastUsed.After(cutoff) {
			delete(ipLimiter.buckets, key)
			removed++
		}
	}
	return removed
}

// Len returns the number of buckets currently tracked by the limiter.
func (ipLimiter *IPRateLimiter) Len() int {
	ipLimiter.mu.Lock()
	defer ipLimiter.mu.Unlock()
	return len(ipLimiter.buckets)
}

// BucketExists reports whether a bucket for ipAddr is currently tracked.
func (ipLimiter *IPRateLimiter) BucketExists(ipAddr string) bool {
	ipLimiter.mu.Lock()
	defer ipLimiter.mu.Unlock()
	_, exists := ipLimiter.buckets[IPAddress(ipAddr)]
	return exists
}

// RunJanitor runs Sweep periodically until ctx is canceled. The loop exits
// promptly on cancellation; an in-progress sweep runs to completion first.
func (ipLimiter *IPRateLimiter) RunJanitor(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultSweepInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			slog.Debug("Rate limiter janitor stopped")
			return
		case <-ticker.C:
			if removed := ipLimiter.Sweep(); removed > 0 {
				slog.Info("Reclaimed idle IP rate-limit buckets", "removed", removed)
			}
		}
	}
}

// AddLimiter creates a new rate limiter and adds it to the map,
// using the IP address as the key. Any existing bucket for the IP is
// replaced.
//
// Deprecated: use Acquire, which tracks in-flight usage so that idle
// reclamation cannot touch a bucket in concurrent use.
func (ipLimiter *IPRateLimiter) AddLimiter(ipAddr string) *rate.Limiter {
	ipLimiter.mu.Lock()
	defer ipLimiter.mu.Unlock()

	b := &bucket{
		limiter:  rate.NewLimiter(ipLimiter.tps, ipLimiter.size),
		lastUsed: ipLimiter.now(),
	}
	ipLimiter.buckets[IPAddress(ipAddr)] = b

	return b.limiter
}

// GetLimiter returns the rate limiter for the provided IP address if it
// exists. Otherwise calls AddLimiter to add a new limiter to the map.
//
// Deprecated: use Acquire, which returns a lease that pins the bucket
// against idle reclamation for the duration of the request.
func (ipLimiter *IPRateLimiter) GetLimiter(ipAddr string) *rate.Limiter {
	ipLimiter.mu.Lock()
	defer ipLimiter.mu.Unlock()

	b, exists := ipLimiter.buckets[IPAddress(ipAddr)]
	if !exists {
		b = &bucket{
			limiter:  rate.NewLimiter(ipLimiter.tps, ipLimiter.size),
			lastUsed: ipLimiter.now(),
		}
		ipLimiter.buckets[IPAddress(ipAddr)] = b
	}
	b.lastUsed = ipLimiter.now()

	return b.limiter
}
