package cache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/tweag/credential-helper/api"
)

func entry(key, expires, headerValue string) api.CachableGetCredentialsResponse {
	return api.CachableGetCredentialsResponse{
		CacheKey: key,
		Response: api.GetCredentialsResponse{
			Expires: expires,
			Headers: map[string][]string{"x-test": {headerValue}},
		},
	}
}

func futureExpiry(d time.Duration) string {
	return time.Now().Add(d).UTC().Format(time.RFC3339)
}

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func mustCacheMiss(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, api.CacheMiss) {
		t.Fatalf("expected cache miss, got: %v", err)
	}
}

func mustHeader(t *testing.T, resp api.GetCredentialsResponse, want string) {
	t.Helper()
	got := resp.Headers["x-test"]
	if len(got) != 1 || got[0] != want {
		t.Fatalf("unexpected x-test header: want %q, got %v", want, got)
	}
}

// TestRetrieveExpiredIsMiss verifies that an expired entry is treated as a
// cache miss and removed, so subsequent reads cannot observe it either.
func TestRetrieveExpiredIsMiss(t *testing.T) {
	ctx := context.Background()
	c := NewMemCache().(*MemCache)

	mustNoErr(t, c.Store(ctx, entry("k", futureExpiry(-time.Hour), "stale")))

	_, err := c.Retrieve(ctx, "k")
	mustCacheMiss(t, err)

	// the expired entry must have been removed
	c.mux.RLock()
	_, ok := c.cache["k"]
	c.mux.RUnlock()
	if ok {
		t.Fatal("expired entry should be deleted on read")
	}

	// subsequent reads still miss
	_, err = c.Retrieve(ctx, "k")
	mustCacheMiss(t, err)

	// a fresh entry for the same key can be stored and read
	mustNoErr(t, c.Store(ctx, entry("k", futureExpiry(time.Hour), "fresh")))
	resp, err := c.Retrieve(ctx, "k")
	mustNoErr(t, err)
	mustHeader(t, resp, "fresh")
}

// TestRetrieveUnparseableExpiryIsMiss verifies that entries with an
// unparseable expiry are treated like expired ones, consistent with Prune.
func TestRetrieveUnparseableExpiryIsMiss(t *testing.T) {
	ctx := context.Background()
	c := NewMemCache().(*MemCache)

	mustNoErr(t, c.Store(ctx, entry("k", "not-a-timestamp", "stale")))
	_, err := c.Retrieve(ctx, "k")
	mustCacheMiss(t, err)
}

// TestStoreKeepsNewerEntry verifies that concurrent stores of the same key
// converge: an earlier-generated response (earlier expiry) never overwrites a
// newer one, regardless of arrival order.
func TestStoreKeepsNewerEntry(t *testing.T) {
	ctx := context.Background()

	older := futureExpiry(time.Hour)
	newer := futureExpiry(2 * time.Hour)

	// newer stored first, older arrives later: newer must win
	c := NewMemCache()
	mustNoErr(t, c.Store(ctx, entry("k", newer, "newer")))
	mustNoErr(t, c.Store(ctx, entry("k", older, "older")))
	resp, err := c.Retrieve(ctx, "k")
	mustNoErr(t, err)
	mustHeader(t, resp, "newer")

	// older stored first, newer arrives later: newer must win
	c = NewMemCache()
	mustNoErr(t, c.Store(ctx, entry("k", older, "older")))
	mustNoErr(t, c.Store(ctx, entry("k", newer, "newer")))
	resp, err = c.Retrieve(ctx, "k")
	mustNoErr(t, err)
	mustHeader(t, resp, "newer")

	// equal expiry: entries are equally fresh, last write wins
	c = NewMemCache()
	mustNoErr(t, c.Store(ctx, entry("k", newer, "first")))
	mustNoErr(t, c.Store(ctx, entry("k", newer, "second")))
	resp, err = c.Retrieve(ctx, "k")
	mustNoErr(t, err)
	mustHeader(t, resp, "second")
}

// TestConcurrentReadWritePrune hammers the cache with concurrent retrieves,
// stores and prunes. A read must never return an expired entry, and a stored
// still-valid entry must never be lost to a concurrent prune.
func TestConcurrentReadWritePrune(t *testing.T) {
	ctx := context.Background()
	c := NewMemCache().(*MemCache)

	const workers = 8
	const iterations = 50

	var wg sync.WaitGroup

	// writers: store a mix of expired and still-valid entries
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				expiry := futureExpiry(time.Hour)
				if j%3 == 0 {
					expiry = futureExpiry(-time.Hour)
				}
				// unique key per writer to avoid interference between writers
				_ = c.Store(ctx, entry(fmt.Sprintf("key-%d", i), expiry, "v"))
			}
		}(i)
	}

	// readers: any successful read must return a non-expired entry
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				resp, err := c.Retrieve(ctx, fmt.Sprintf("key-%d", i))
				if err != nil {
					continue // cache miss is fine
				}
				ts, parseErr := time.Parse(time.RFC3339, resp.Expires)
				if parseErr != nil {
					t.Errorf("read returned unparseable expiry: %v", parseErr)
					return
				}
				if !ts.After(time.Now()) {
					t.Error("read returned an expired entry")
					return
				}
			}
		}(i)
	}

	// pruners
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				_ = c.Prune(ctx)
			}
		}()
	}
	wg.Wait()

	// store still-valid entries while pruning, then verify none of them was lost
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = c.Prune(ctx)
			}
		}
	}()
	const keepers = 16
	for i := 0; i < keepers; i++ {
		mustNoErr(t, c.Store(ctx, entry(fmt.Sprintf("keeper-%d", i), futureExpiry(time.Hour), "keep")))
	}
	close(stop)
	wg.Wait()

	for i := 0; i < keepers; i++ {
		resp, err := c.Retrieve(ctx, fmt.Sprintf("keeper-%d", i))
		if err != nil {
			t.Fatalf("valid entry lost to concurrent prune: %v", err)
		}
		mustHeader(t, resp, "keep")
	}

	// after a final prune, no expired entries may remain
	mustNoErr(t, c.Prune(ctx))
	c.mux.RLock()
	defer c.mux.RUnlock()
	for key, v := range c.cache {
		ts, err := time.Parse(time.RFC3339, v.Response.Expires)
		if err != nil {
			t.Fatalf("entry %q with unparseable expiry survived prune", key)
		}
		if !ts.After(time.Now()) {
			t.Fatalf("expired entry %q survived prune", key)
		}
	}
}
