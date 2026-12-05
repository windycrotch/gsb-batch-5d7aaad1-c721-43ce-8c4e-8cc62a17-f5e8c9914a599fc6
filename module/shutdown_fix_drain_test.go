package module

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cyinx/einx/event"
)

const (
	sfDrainCtrlID ProtoTypeID = 9001
	sfDrainMsgID  ProtoTypeID = 9002
)

// TestCloseDrainsQueuedEvents verifies the core shutdown contract: events
// already enqueued when Close starts are all processed to completion in FIFO
// order (drain), Close returns in bounded time and the single worker
// goroutine exits (WaitGroup reaches zero). No event is left half-handled.
func TestCloseDrainsQueuedEvents(t *testing.T) {
	sfUseShortCloseTimeout(t, 3*time.Second)

	tm := sfNewTestModule(t, "test_drain_order")
	rec := &sfIntRecorder{}
	ready := tm.armReady(sfDrainCtrlID)

	tm.m.RegisterHandler(sfDrainMsgID, func(ctx Context, data interface{}) {
		rec.add(data.(int))
	})

	// Push the readiness control event through the real PostData entry.
	tm.m.PostData(event.EVENT_TCP_READ_MSG, sfDrainCtrlID, nil, 0)
	tm.waitReady(ready, 5*time.Second)

	const n = 250 // > MODULE_EVENT_LENGTH so multiple batches are exercised
	for i := 1; i <= n; i++ {
		tm.m.PostData(event.EVENT_TCP_READ_MSG, sfDrainMsgID, nil, i)
	}

	start := time.Now()
	tm.closeWithin(5 * time.Second)
	closeElapsed := time.Since(start)
	tm.waitWorkerGroup(5 * time.Second)

	if closeElapsed > 5*time.Second {
		t.Fatalf("Close took too long: %v", closeElapsed)
	}

	got := rec.snapshot()
	if len(got) != n {
		t.Fatalf("drain processed %d/%d events", len(got), n)
	}
	for i, v := range got {
		if v != i+1 {
			t.Fatalf("drain order/content broken at index %d: got %d want %d (full=%v)", i, v, i+1, got)
		}
	}

	stats := tm.m.Stats()
	if stats.Dropped != 0 {
		t.Fatalf("expected no dropped events in clean drain, got %d", stats.Dropped)
	}
	if stats.Panics != 0 {
		t.Fatalf("expected no panics, got %d", stats.Panics)
	}
	// processedCount includes the one readiness control event plus n data events.
	if stats.Processed != int64(n+1) {
		t.Fatalf("processed counter = %d, want %d (stats=%+v)", stats.Processed, n+1, stats)
	}
	if !stats.Closing {
		t.Fatal("Stats().Closing should be true after Close")
	}

	// Close must be idempotent and return immediately on a closed module.
	second := make(chan struct{})
	go func() { tm.m.Close(); close(second) }()
	select {
	case <-second:
	case <-time.After(time.Second):
		t.Fatal("second Close call did not return")
	}

	select {
	case <-tm.m.workerDone:
	default:
		t.Fatal("workerDone channel not closed after worker exit")
	}
}

// TestCloseConcurrentWithPushEveryEventHasFate hammers the module with
// concurrent producers while Close is racing them. The guarantee under test:
// Close returns in bounded time, the worker exits, and every pushed event is
// accounted for exactly once as either processed (drained) or explicitly
// dropped at the closed gate.
func TestCloseConcurrentWithPushEveryEventHasFate(t *testing.T) {
	sfUseShortCloseTimeout(t, 10*time.Second)

	tm := sfNewTestModule(t, "test_drain_concurrent")
	rec := &sfIntRecorder{}
	ready := tm.armReady(sfDrainCtrlID + 1)

	tm.m.RegisterHandler(sfDrainMsgID+1, func(ctx Context, data interface{}) {
		// Tiny yield widens the race window so pushes pile up and the drain
		// has real work; the handler stays fast and panic-free.
		time.Sleep(200 * time.Microsecond)
		rec.add(data.(int))
	})

	tm.m.PostData(event.EVENT_TCP_READ_MSG, sfDrainCtrlID+1, nil, 0)
	tm.waitReady(ready, 5*time.Second)

	const producers = 12
	const perProducer = 60
	var pushed int64
	release := make(chan struct{})
	var wg sync.WaitGroup
	for p := 0; p < producers; p++ {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			<-release
			for i := 0; i < perProducer; i++ {
				idx := p*perProducer + i
				atomic.AddInt64(&pushed, 1)
				tm.m.PostData(event.EVENT_TCP_READ_MSG, sfDrainMsgID+1, nil, idx)
			}
		}(p)
	}

	// Release producers and close at the same instant.
	close(release)
	closeDone := make(chan struct{})
	go func() {
		tm.m.Close()
		close(closeDone)
	}()

	select {
	case <-closeDone:
	case <-time.After(15 * time.Second):
		t.Fatal("Close did not return within 15s under concurrent push")
	}
	tm.waitWorkerGroup(10 * time.Second)
	wg.Wait()

	totalPushed := atomic.LoadInt64(&pushed)
	stats := tm.m.Stats()

	// One readiness control event was processed; every other push must be
	// either processed or rejected-dropped.
	accounted := stats.Processed - 1 + stats.Dropped
	if accounted != totalPushed {
		t.Fatalf("event fate accounting mismatch: processed=%d dropped=%d -> accounted=%d, pushed=%d (stats=%+v)",
			stats.Processed, stats.Dropped, accounted, totalPushed, stats)
	}

	// Every processed data event actually ran its handler to completion
	// (recorder append is the last action of the handler).
	if int64(rec.len()) != stats.Processed-1 {
		t.Fatalf("recorder saw %d handler completions but processed data count is %d", rec.len(), stats.Processed-1)
	}
	if stats.Panics != 0 {
		t.Fatalf("unexpected panics: %d", stats.Panics)
	}
}

// TestWorkerPoolCloseDrainsAllWorkers exercises the WorkerPool entry
// (CreateWorkers/Start/Close) used by the game server for sharded workers:
// every pooled worker drains its own queue and Close returns.
func TestWorkerPoolCloseDrainsAllWorkers(t *testing.T) {
	sfUseShortCloseTimeout(t, 3*time.Second)

	pool := CreateWorkers(sfUniqueName("test_drain_pool"), 4)
	var mu sync.Mutex
	got := make(map[int]int)
	pool.RegisterHandler(sfDrainMsgID+2, func(ctx Context, data interface{}) {
		v := data.(int)
		mu.Lock()
		got[v]++
		mu.Unlock()
	})
	pool.Start()

	// Enqueue through the real slot modules (the same EventReceiver entry the
	// network layer uses); each shard must drain its own queue on Close.
	const perSlot = 25
	for i := 0; i < 4; i++ {
		slot := pool.Slot(i)
		receiver := slot.(event.EventReceiver)
		for j := 0; j < perSlot; j++ {
			receiver.PostData(event.EVENT_TCP_READ_MSG, sfDrainMsgID+2, nil, i*perSlot+j)
		}
	}

	done := make(chan struct{})
	go func() { pool.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("WorkerPool.Close did not return within 10s")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 4*perSlot {
		t.Fatalf("pool drained %d/%d routed messages", len(got), 4*perSlot)
	}
}
