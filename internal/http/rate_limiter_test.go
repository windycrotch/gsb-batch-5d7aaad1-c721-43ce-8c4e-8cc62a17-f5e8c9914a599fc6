package http

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

// fakeClock is a mutable time source for deterministic sweep tests.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Unix(1_700_000_000, 0)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// TestIPRateLimiter_RecountAfterEviction verifies that an idle bucket is
// removed after the TTL and that the next request for the same IP gets a
// fresh bucket with a full burst allowance (re-counting from zero).
func TestIPRateLimiter_RecountAfterEviction(t *testing.T) {
	clock := newFakeClock()
	// tps=1, burst=1: a fresh bucket admits exactly one immediate request.
	limiter := NewIPRateLimiter(rate.Limit(1), 1,
		WithIdleTTL(time.Minute), WithClock(clock.Now))

	const ip = "203.0.113.10"

	// First bucket: consume its single token.
	lease := limiter.Acquire(ip)
	if !lease.Allow() {
		t.Fatal("first request on a fresh bucket should be allowed")
	}
	if lease.Allow() {
		t.Fatal("second immediate request must be rejected by the exhausted bucket")
	}
	lease.Release()

	if !limiter.BucketExists(ip) || limiter.Len() != 1 {
		t.Fatalf("bucket should exist after use, len=%d", limiter.Len())
	}

	// Not idle long enough: sweep must retain the bucket.
	clock.Advance(30 * time.Second)
	if removed := limiter.Sweep(); removed != 0 {
		t.Fatalf("sweep removed %d buckets before TTL", removed)
	}
	if !limiter.BucketExists(ip) {
		t.Fatal("bucket must be retained within the idle TTL")
	}

	// Idle past the TTL: sweep reclaims the bucket.
	clock.Advance(40 * time.Second)
	if removed := limiter.Sweep(); removed != 1 {
		t.Fatalf("sweep removed = %d, want 1", removed)
	}
	if limiter.BucketExists(ip) || limiter.Len() != 0 {
		t.Fatalf("bucket should be reclaimed, len=%d", limiter.Len())
	}

	// The IP returns: a brand-new bucket is created and counts again.
	newLease := limiter.Acquire(ip)
	if !newLease.Allow() {
		t.Fatal("request after reclamation must use a fresh bucket and be allowed")
	}
	if newLease.Allow() {
		t.Fatal("fresh bucket with burst 1 must reject the next immediate request")
	}
	newLease.Release()

	if limiter.Len() != 1 {
		t.Fatalf("expected exactly one new bucket, len=%d", limiter.Len())
	}
}

// TestIPRateLimiter_ActiveBucketPinned verifies that a bucket with an
// outstanding lease is never reclaimed, even if its last-used timestamp is
// older than the TTL.
func TestIPRateLimiter_ActiveBucketPinned(t *testing.T) {
	clock := newFakeClock()
	limiter := NewIPRateLimiter(rate.Limit(100), 10,
		WithIdleTTL(time.Second), WithClock(clock.Now))

	const ip = "198.51.100.7"
	lease := limiter.Acquire(ip)
	if !lease.Allow() {
		t.Fatal("request should be allowed")
	}

	// The request is still being processed (lease held) while the clock
	// advances far beyond the idle TTL.
	clock.Advance(time.Hour)
	if removed := limiter.Sweep(); removed != 0 {
		t.Fatalf("active bucket must not be reclaimed, removed=%d", removed)
	}
	if !limiter.BucketExists(ip) {
		t.Fatal("active bucket was reclaimed while its lease was outstanding")
	}

	// Once the request finishes, the idle timer restarts from release time.
	lease.Release()
	if removed := limiter.Sweep(); removed != 0 {
		t.Fatalf("bucket just released must still be fresh, removed=%d", removed)
	}
	clock.Advance(2 * time.Second)
	if removed := limiter.Sweep(); removed != 1 {
		t.Fatalf("released bucket should now be reclaimable, removed=%d want 1", removed)
	}
	if limiter.BucketExists(ip) {
		t.Fatal("bucket should have been reclaimed after idle period")
	}
}

// TestIPRateLimiter_SweepKeepsActiveAmongIdle mixes leased and idle buckets
// and asserts only the idle ones are removed.
func TestIPRateLimiter_SweepKeepsActiveAmongIdle(t *testing.T) {
	clock := newFakeClock()
	limiter := NewIPRateLimiter(rate.Limit(100), 10,
		WithIdleTTL(time.Minute), WithClock(clock.Now))

	activeLease := limiter.Acquire("10.0.0.1")
	idle1 := limiter.Acquire("10.0.0.2")
	idle1.Release()
	idle2 := limiter.Acquire("10.0.0.3")
	idle2.Release()

	clock.Advance(2 * time.Minute)
	if removed := limiter.Sweep(); removed != 2 {
		t.Fatalf("removed = %d, want 2 idle buckets", removed)
	}
	if !limiter.BucketExists("10.0.0.1") {
		t.Fatal("active bucket must survive sweep")
	}
	if limiter.BucketExists("10.0.0.2") || limiter.BucketExists("10.0.0.3") {
		t.Fatal("idle buckets should have been removed")
	}
	activeLease.Release()
}

// TestIPRateLimiter_JanitorEvictsIdle runs the background sweep loop with
// real short timing and verifies eventual reclamation.
func TestIPRateLimiter_JanitorEvictsIdle(t *testing.T) {
	limiter := NewIPRateLimiter(rate.Limit(100), 10,
		WithIdleTTL(80*time.Millisecond))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go limiter.RunJanitor(ctx, 20*time.Millisecond)

	lease := limiter.Acquire("172.16.4.4")
	lease.Release()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !limiter.BucketExists("172.16.4.4") {
			return // reclaimed by the janitor
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("janitor did not reclaim the idle bucket within 2s")
}

// TestIPRateLimiter_JanitorStopsOnCancel verifies the loop exits when the
// context is canceled.
func TestIPRateLimiter_JanitorStopsOnCancel(t *testing.T) {
	limiter := NewIPRateLimiter(rate.Limit(100), 10)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		limiter.RunJanitor(ctx, 5*time.Millisecond)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("janitor loop did not stop after context cancellation")
	}
}

// TestIPRateLimiter_Concurrent exercises Acquire/Allow/Release and Sweep
// concurrently. It is primarily a race-detector test.
func TestIPRateLimiter_Concurrent(_ *testing.T) {
	limiter := NewIPRateLimiter(rate.Limit(1_000_000), 10_000,
		WithIdleTTL(20*time.Millisecond))

	var wg sync.WaitGroup
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				ip := fmt.Sprintf("10.%d.%d.%d", g%4, i%20, i%250)
				lease := limiter.Acquire(ip)
				_ = lease.Allow()
				if i%7 == 0 {
					time.Sleep(time.Millisecond)
				}
				lease.Release()
			}
		}(g)
	}

	stopSweep := make(chan struct{})
	var sweepWG sync.WaitGroup
	sweepWG.Add(1)
	go func() {
		defer sweepWG.Done()
		for {
			select {
			case <-stopSweep:
				return
			default:
				limiter.Sweep()
				time.Sleep(time.Millisecond)
			}
		}
	}()

	wg.Wait()
	close(stopSweep)
	sweepWG.Wait()
}

// TestIPWhiteList_Matching covers exact IPs and CIDR networks used by
// the hot-reload manager.
func TestIPWhiteList_Matching(t *testing.T) {
	wl, err := NewIPWhiteList([]string{
		"127.0.0.1",
		"10.0.0.0/8",
		"2001:db8::/32",
		"  ", // blank entries are skipped
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{
		"127.0.0.1":     true,
		"127.0.0.2":     false,
		"10.1.2.3":      true,
		"11.0.0.1":      false,
		"2001:db8:1::1": true,
		"2001:db9::1":   false,
		"not-an-ip":     false,
		"0.0.0.0":       false, // no allow-any prefix configured
	}
	for ip, want := range cases {
		if got := wl.isAllowed(ip); got != want {
			t.Errorf("isAllowed(%q) = %v, want %v", ip, got, want)
		}
	}

	anyWL, err := NewIPWhiteList([]string{"0.0.0.0/0"})
	if err != nil {
		t.Fatal(err)
	}
	if !anyWL.isAllowed("8.8.8.8") {
		t.Error("0.0.0.0/0 should allow every IPv4 address")
	}
}

func TestNewIPWhiteList_InvalidEntry(t *testing.T) {
	if _, err := NewIPWhiteList([]string{"999.1.1.1"}); err == nil {
		t.Fatal("expected error for invalid IP entry")
	}
}
