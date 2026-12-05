package idempotency

import (
	"context"
	"sync"
	"testing"
)

func TestMemoryStoreClaimLifecycle(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	claimed, rec, err := store.Claim(ctx, "req-1", "demo")
	if err != nil || !claimed || rec == nil {
		t.Fatalf("first Claim = (%v, %v, %v), want claimed=true", claimed, rec, err)
	}
	if rec.Status != StatusPending || rec.RequestID != "req-1" || rec.Name != "demo" {
		t.Fatalf("unexpected record: %+v", rec)
	}

	// Second claim returns the existing pending record and claimed=false.
	claimed, rec2, err := store.Claim(ctx, "req-1", "demo")
	if err != nil || claimed || rec2 == nil || rec2.Status != StatusPending {
		t.Fatalf("second Claim = (%v, %+v, %v), want existing pending", claimed, rec2, err)
	}

	if err := store.Complete(ctx, "req-1", "task-1"); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	got, err := store.Get(ctx, "req-1")
	if err != nil || got == nil || got.Status != StatusSucceeded || got.TaskID != "task-1" || !got.Queued {
		t.Fatalf("Get after Complete = (%+v, %v)", got, err)
	}

	// Claim after completion replays the succeeded record.
	claimed, rec3, err := store.Claim(ctx, "req-1", "demo")
	if err != nil || claimed || rec3.Status != StatusSucceeded {
		t.Fatalf("post-complete Claim = (%v, %+v, %v), want succeeded replay", claimed, rec3, err)
	}

	// Release frees the id; a fresh claim is possible (failure-retry path).
	if err := store.Release(ctx, "req-1"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	got, _ = store.Get(ctx, "req-1")
	if got != nil {
		t.Fatalf("Get after Release = %+v, want nil", got)
	}
	claimed, _, err = store.Claim(ctx, "req-1", "demo")
	if err != nil || !claimed {
		t.Fatalf("Claim after Release = (%v, %v), want claimed=true", claimed, err)
	}
}

func TestMemoryStoreClaimConcurrentSameID(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	const n = 64
	var wg sync.WaitGroup
	claims := make(chan bool, n)
	errs := make(chan error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			claimed, _, err := store.Claim(ctx, "same-id", "demo")
			if err != nil {
				errs <- err
				return
			}
			claims <- claimed
		}()
	}
	close(start)
	wg.Wait()
	close(claims)
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent Claim error: %v", err)
	}
	owners := 0
	for claimed := range claims {
		if claimed {
			owners++
		}
	}
	if owners != 1 {
		t.Fatalf("expected exactly 1 claim owner, got %d", owners)
	}
}

func TestMemoryMarkerOnceConcurrent(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	const n = 64
	var wg sync.WaitGroup
	marks := make(chan bool, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, err := store.MarkOnce(ctx, "dup-id")
			if err != nil {
				t.Errorf("MarkOnce: %v", err)
				return
			}
			marks <- ok
		}()
	}
	close(start)
	wg.Wait()
	close(marks)

	granted := 0
	for ok := range marks {
		if ok {
			granted++
		}
	}
	if granted != 1 {
		t.Fatalf("expected exactly 1 MarkOnce grant, got %d", granted)
	}
	if store.MarkerCount() != 1 {
		t.Fatalf("MarkerCount = %d, want 1", store.MarkerCount())
	}

	// Releasing allows a retry to execute again.
	if err := store.ReleaseMarker(ctx, "dup-id"); err != nil {
		t.Fatalf("ReleaseMarker: %v", err)
	}
	ok, err := store.MarkOnce(ctx, "dup-id")
	if err != nil || !ok {
		t.Fatalf("MarkOnce after release = (%v, %v), want granted", ok, err)
	}
}

func TestNopMarkerAlwaysGrants(t *testing.T) {
	m := NopMarker{}
	for i := 0; i < 3; i++ {
		ok, err := m.MarkOnce(context.Background(), "any")
		if err != nil || !ok {
			t.Fatalf("NopMarker.MarkOnce = (%v, %v), want true,nil", ok, err)
		}
	}
	if err := m.ReleaseMarker(context.Background(), "any"); err != nil {
		t.Fatalf("NopMarker.ReleaseMarker: %v", err)
	}
}
