package idempotency_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/openchami/magellan/internal/idempotency"
)

func newTempStore(t *testing.T, ttl time.Duration) (*idempotency.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "idempotency.db")
	store, err := idempotency.Open(idempotency.Config{
		Path:          path,
		TTL:           ttl,
		SweepInterval: time.Hour, // keep the sweeper out of timing-sensitive tests
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, path
}

func TestAcquireLeaderAndFollowerMerge(t *testing.T) {
	store, _ := newTempStore(t, time.Minute)
	const key, fp = "key-1", "fp-1"

	lease, rec, err := store.Acquire(context.Background(), key, fp)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if lease == nil {
		t.Fatal("first acquire should return a leader lease")
	}
	if rec != nil {
		t.Fatalf("leader acquire should not return an existing record, got %+v", rec)
	}

	// Same key + same fingerprint while executing: no lease, record reports
	// executing so the follower waits instead of acting.
	lease2, rec2, err := store.Acquire(context.Background(), key, fp)
	if err != nil {
		t.Fatalf("follower acquire: %v", err)
	}
	if lease2 != nil {
		t.Fatal("follower must not receive a lease")
	}
	if rec2 == nil || rec2.Status != idempotency.StatusExecuting {
		t.Fatalf("follower should see an executing record, got %+v", rec2)
	}
}

func TestConflictOnDifferentFingerprint(t *testing.T) {
	store, _ := newTempStore(t, time.Minute)
	const key = "key-conflict"

	lease, _, err := store.Acquire(context.Background(), key, "fp-a")
	if err != nil || lease == nil {
		t.Fatalf("leader acquire: lease=%v err=%v", lease, err)
	}
	if err := lease.Complete(202, []byte(`{"issued":true}`)); err != nil {
		t.Fatalf("complete: %v", err)
	}

	_, _, err = store.Acquire(context.Background(), key, "fp-b")
	if !errors.Is(err, idempotency.ErrConflict) {
		t.Fatalf("want ErrConflict, got %v", err)
	}

	// The conflict must also be rejected while the key is still executing.
	key2 := "key-conflict-2"
	lease2, _, err := store.Acquire(context.Background(), key2, "fp-a")
	if err != nil || lease2 == nil {
		t.Fatalf("leader acquire 2: %v", err)
	}
	if _, _, err := store.Acquire(context.Background(), key2, "fp-other"); !errors.Is(err, idempotency.ErrConflict) {
		t.Fatalf("executing conflict: want ErrConflict, got %v", err)
	}
}

func TestReplayReturnsStoredResponseVerbatim(t *testing.T) {
	store, _ := newTempStore(t, time.Minute)
	const key, fp = "key-replay", "fp-1"
	body := []byte(`{"operation":"on","status":"confirmed"}`)

	lease, _, err := store.Acquire(context.Background(), key, fp)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if err := lease.Complete(200, body); err != nil {
		t.Fatalf("complete: %v", err)
	}

	_, rec, err := store.Acquire(context.Background(), key, fp)
	if err != nil {
		t.Fatalf("replay acquire: %v", err)
	}
	if rec.Status != idempotency.StatusCompleted || rec.StatusCode != 200 {
		t.Fatalf("unexpected replay record: %+v", rec)
	}
	if string(rec.Response) != string(body) {
		t.Fatalf("replay body = %q, want %q", rec.Response, body)
	}
}

func TestWaitBlocksUntilLeaderCompletes(t *testing.T) {
	store, _ := newTempStore(t, time.Minute)
	const key, fp = "key-wait", "fp-1"

	lease, _, err := store.Acquire(context.Background(), key, fp)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if _, _, err := store.Acquire(context.Background(), key, fp); err != nil {
		t.Fatalf("follower acquire: %v", err)
	}

	waited := make(chan *idempotency.Record, 1)
	go func() {
		rec, err := store.Wait(context.Background(), key)
		if err != nil {
			t.Errorf("wait: %v", err)
			return
		}
		waited <- rec
	}()

	select {
	case <-waited:
		t.Fatal("Wait returned before the leader completed")
	case <-time.After(50 * time.Millisecond):
	}

	want := []byte(`{"issued":true}`)
	if err := lease.Complete(202, want); err != nil {
		t.Fatalf("complete: %v", err)
	}

	select {
	case rec := <-waited:
		if rec.Status != idempotency.StatusCompleted || string(rec.Response) != string(want) {
			t.Fatalf("waiters got %+v", rec)
		}
	case <-time.After(time.Second):
		t.Fatal("Wait did not unwrap after completion")
	}
}

func TestConcurrentAcquireElectsSingleLeader(t *testing.T) {
	store, _ := newTempStore(t, time.Minute)
	const key, fp = "key-fanout", "fp-1"

	var (
		leaders   int
		followers int
		mu        sync.Mutex
		wg        sync.WaitGroup
	)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lease, _, err := store.Acquire(context.Background(), key, fp)
			if err != nil {
				t.Errorf("acquire: %v", err)
				return
			}
			mu.Lock()
			if lease != nil {
				leaders++
			} else {
				followers++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if leaders != 1 || followers != 49 {
		t.Fatalf("leaders=%d followers=%d, want 1 and 49", leaders, followers)
	}
}

func TestDrainRejectsNewKeysButAdmitsKnownKeys(t *testing.T) {
	store, _ := newTempStore(t, time.Minute)

	// A key already in flight must keep converging.
	lease, _, err := store.Acquire(context.Background(), "in-flight", "fp-1")
	if err != nil {
		t.Fatalf("acquire in-flight: %v", err)
	}
	// A completed key must remain replayable.
	leaseDone, _, err := store.Acquire(context.Background(), "done", "fp-1")
	if err != nil {
		t.Fatalf("acquire done: %v", err)
	}
	if err := leaseDone.Complete(202, []byte(`{}`)); err != nil {
		t.Fatalf("complete done: %v", err)
	}

	store.BeginDrain()
	if !store.Draining() {
		t.Fatal("Draining() should report true after BeginDrain")
	}

	if _, _, err := store.Acquire(context.Background(), "brand-new", "fp-1"); !errors.Is(err, idempotency.ErrDraining) {
		t.Fatalf("new key during drain: want ErrDraining, got %v", err)
	}
	if _, rec, err := store.Acquire(context.Background(), "done", "fp-1"); err != nil || rec.Status != idempotency.StatusCompleted {
		t.Fatalf("replay during drain failed: rec=%+v err=%v", rec, err)
	}
	if _, rec, err := store.Acquire(context.Background(), "in-flight", "fp-1"); err != nil || rec.Status != idempotency.StatusExecuting {
		t.Fatalf("in-flight merge during drain failed: rec=%+v err=%v", rec, err)
	}

	// In-flight leaders still finalize so requests converge to a terminal state.
	if err := lease.Complete(202, []byte(`{"issued":true}`)); err != nil {
		t.Fatalf("complete in-flight during drain: %v", err)
	}
}

func TestTTLExpiryAllowsReuse(t *testing.T) {
	now := time.Now()
	clock := &mutableClock{t: now}
	path := filepath.Join(t.TempDir(), "idempotency.db")
	store, err := idempotency.Open(idempotency.Config{
		Path:          path,
		TTL:           time.Minute,
		SweepInterval: time.Hour,
		Now:           clock.get,
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = store.Close() }()

	const key, fp = "key-ttl", "fp-1"
	lease, _, err := store.Acquire(context.Background(), key, fp)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if err := lease.Complete(200, []byte(`{}`)); err != nil {
		t.Fatalf("complete: %v", err)
	}

	// Within the window: replay, no new lease.
	if _, rec, err := store.Acquire(context.Background(), key, fp); err != nil || rec.Status != idempotency.StatusCompleted {
		t.Fatalf("replay within TTL: rec=%+v err=%v", rec, err)
	}

	// After expiry: the same key behaves as a brand-new request.
	clock.t = now.Add(2 * time.Minute)
	lease2, rec, err := store.Acquire(context.Background(), key, fp)
	if err != nil {
		t.Fatalf("acquire after TTL: %v", err)
	}
	if lease2 == nil || rec != nil {
		t.Fatalf("expired key should grant a new lease, got lease=%v rec=%+v", lease2, rec)
	}
}

func TestPersistsAcrossReopen(t *testing.T) {
	_, path := newTempStore(t, time.Minute)

	store1, err := idempotency.Open(idempotency.Config{Path: path, TTL: time.Minute, SweepInterval: time.Hour})
	if err != nil {
		t.Fatalf("open 1: %v", err)
	}
	lease, _, err := store1.Acquire(context.Background(), "persisted", "fp-1")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	body := []byte(`{"operation":"off","status":"confirmed"}`)
	if err := lease.Complete(200, body); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if err := store1.Close(); err != nil {
		t.Fatalf("close 1: %v", err)
	}

	store2, err := idempotency.Open(idempotency.Config{Path: path, TTL: time.Minute, SweepInterval: time.Hour})
	if err != nil {
		t.Fatalf("open 2: %v", err)
	}
	defer func() { _ = store2.Close() }()

	lease2, rec, err := store2.Acquire(context.Background(), "persisted", "fp-1")
	if err != nil {
		t.Fatalf("acquire after restart: %v", err)
	}
	if lease2 != nil {
		t.Fatal("a completed record must survive restart and block re-execution")
	}
	if rec.StatusCode != 200 || string(rec.Response) != string(body) {
		t.Fatalf("replayed record after restart = %+v", rec)
	}

	// A different fingerprint on the same key is still a conflict after restart.
	if _, _, err := store2.Acquire(context.Background(), "persisted", "fp-other"); !errors.Is(err, idempotency.ErrConflict) {
		t.Fatalf("conflict after restart: want ErrConflict, got %v", err)
	}
}

func TestRecoversExecutingRecordAfterCrash(t *testing.T) {
	_, path := newTempStore(t, time.Minute)

	store1, err := idempotency.Open(idempotency.Config{Path: path, TTL: time.Minute, SweepInterval: time.Hour})
	if err != nil {
		t.Fatalf("open 1: %v", err)
	}
	lease, _, err := store1.Acquire(context.Background(), "crashed", "fp-1")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	_ = lease
	// Simulate a process that dies before recording an outcome.
	if err := store1.Close(); err != nil {
		t.Fatalf("close 1: %v", err)
	}

	store2, err := idempotency.Open(idempotency.Config{Path: path, TTL: time.Minute, SweepInterval: time.Hour})
	if err != nil {
		t.Fatalf("open 2: %v", err)
	}
	defer func() { _ = store2.Close() }()

	lease2, rec, err := store2.Acquire(context.Background(), "crashed", "fp-1")
	if err != nil {
		t.Fatalf("acquire after crash: %v", err)
	}
	if lease2 != nil {
		t.Fatal("a crashed in-flight record must not be re-executed")
	}
	if rec.Status != idempotency.StatusCompleted || rec.StatusCode != 202 {
		t.Fatalf("recovered record = %+v, want completed/202", rec)
	}
	if len(rec.Response) == 0 {
		t.Fatal("recovered record must carry an honest issued-but-unconfirmed body")
	}
}

func TestOpenCreatesNestedDirectory(t *testing.T) {
	nested := filepath.Join(t.TempDir(), "a", "b", "c", "idempotency.db")
	store, err := idempotency.Open(idempotency.Config{
		Path:          nested,
		TTL:           time.Minute,
		SweepInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("open with nested path: %v", err)
	}
	if lease, _, err := store.Acquire(context.Background(), "k", "fp"); err != nil || lease == nil {
		t.Fatalf("acquire after nested open: lease=%v err=%v", lease, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

type mutableClock struct{ t time.Time }

func (m *mutableClock) get() time.Time { return m.t }
