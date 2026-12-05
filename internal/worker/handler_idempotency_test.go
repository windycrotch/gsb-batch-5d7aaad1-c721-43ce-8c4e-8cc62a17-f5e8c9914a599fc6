package worker

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hibiken/asynq"
	"go.uber.org/zap"

	"github.com/arixbit/ginblade/internal/idempotency"
	"github.com/arixbit/ginblade/internal/task"
	applog "github.com/arixbit/ginblade/pkg/log"
)

func init() {
	applog.SetLogger(zap.NewNop())
}

// countingEffect is an injectable business effect with an atomic invocation
// counter and an optional scripted failure for the first N calls.
type countingEffect struct {
	calls     atomic.Int64
	failFirst atomic.Int64
	mu        sync.Mutex
	seen      []task.ExamplePayload
}

func (e *countingEffect) run(_ context.Context, p task.ExamplePayload) error {
	e.calls.Add(1)
	e.mu.Lock()
	e.seen = append(e.seen, p)
	e.mu.Unlock()
	if e.failFirst.Load() > 0 {
		e.failFirst.Add(-1)
		return errors.New("business effect boom")
	}
	return nil
}

func (e *countingEffect) callCount() int64 { return e.calls.Load() }

func (e *countingEffect) seenPayloads() []task.ExamplePayload {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]task.ExamplePayload(nil), e.seen...)
}

func exampleTaskWithRequestID(t *testing.T, requestID, name string) *asynq.Task {
	t.Helper()
	payload, err := json.Marshal(task.ExamplePayload{Name: name, RequestID: requestID, TraceID: "trace-w"})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return asynq.NewTask(task.TypeExampleTask, payload)
}

// A7: two deliveries carrying the same request_id perform the business effect
// exactly once; the duplicate is acknowledged and skipped.
func TestHandleExampleTaskDuplicateRequestIDExecutesOnce(t *testing.T) {
	marker := idempotency.NewMemoryStore()
	effect := &countingEffect{}
	deps := &Deps{
		Dedup:         marker,
		ExampleEffect: effect.run,
	}

	tk := exampleTaskWithRequestID(t, "worker-dup-1", "demo")
	if err := deps.HandleExampleTask(context.Background(), tk); err != nil {
		t.Fatalf("first handling: %v", err)
	}
	// A second delivery (for example an asynq redelivery or a duplicated enqueue
	// with a different asynq task id but the same request_id).
	tk2 := exampleTaskWithRequestID(t, "worker-dup-1", "demo")
	if err := deps.HandleExampleTask(context.Background(), tk2); err != nil {
		t.Fatalf("duplicate handling should be acknowledged: %v", err)
	}

	if got := effect.callCount(); got != 1 {
		t.Fatalf("business effect calls = %d, want 1", got)
	}
	seen := effect.seenPayloads()
	if len(seen) != 1 || seen[0].RequestID != "worker-dup-1" {
		t.Fatalf("unexpected effect payloads: %+v", seen)
	}
}

// A7 concurrency: many simultaneous deliveries of one request_id run the
// effect exactly once.
func TestHandleExampleTaskConcurrentDuplicatesExecutesOnce(t *testing.T) {
	marker := idempotency.NewMemoryStore()
	effect := &countingEffect{}
	deps := &Deps{Dedup: marker, ExampleEffect: effect.run}

	const n = 32
	var wg sync.WaitGroup
	errs := make(chan error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			tk := exampleTaskWithRequestID(t, "worker-concurrent-1", "demo")
			if err := deps.HandleExampleTask(context.Background(), tk); err != nil {
				errs <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent handler error: %v", err)
	}
	if got := effect.callCount(); got != 1 {
		t.Fatalf("business effect calls = %d, want 1", got)
	}
}

// Different request ids each perform the effect once even with the same name.
func TestHandleExampleTaskDifferentRequestIDsEachExecute(t *testing.T) {
	marker := idempotency.NewMemoryStore()
	effect := &countingEffect{}
	deps := &Deps{Dedup: marker, ExampleEffect: effect.run}

	for _, id := range []string{"worker-a", "worker-b", "worker-c"} {
		tk := exampleTaskWithRequestID(t, id, "same-name")
		if err := deps.HandleExampleTask(context.Background(), tk); err != nil {
			t.Fatalf("handle %s: %v", id, err)
		}
	}
	if got := effect.callCount(); got != 3 {
		t.Fatalf("business effect calls = %d, want 3", got)
	}
}

// When the business effect fails, the marker is released so an asynq retry can
// execute the effect; the failed attempt does not permanently dedupe the id.
func TestHandleExampleTaskEffectFailureReleasesMarkerForRetry(t *testing.T) {
	marker := idempotency.NewMemoryStore()
	effect := &countingEffect{}
	effect.failFirst.Store(1)
	deps := &Deps{Dedup: marker, ExampleEffect: effect.run}

	tk := exampleTaskWithRequestID(t, "worker-retry-1", "demo")
	if err := deps.HandleExampleTask(context.Background(), tk); err == nil {
		t.Fatal("expected first handling to return the effect error")
	}
	if got := effect.callCount(); got != 1 {
		t.Fatalf("effect calls after failure = %d, want 1", got)
	}

	// asynq retries the same task; the marker must have been released.
	if err := deps.HandleExampleTask(context.Background(), tk); err != nil {
		t.Fatalf("retry handling: %v", err)
	}
	if got := effect.callCount(); got != 2 {
		t.Fatalf("effect calls after retry = %d, want 2", got)
	}

	// A further duplicate after success is skipped.
	if err := deps.HandleExampleTask(context.Background(), tk); err != nil {
		t.Fatalf("post-success duplicate: %v", err)
	}
	if got := effect.callCount(); got != 2 {
		t.Fatalf("effect calls after final duplicate = %d, want 2", got)
	}
}

// Tasks without a request_id keep the legacy behavior and always execute.
func TestHandleExampleTaskWithoutRequestIDAlwaysExecutes(t *testing.T) {
	effect := &countingEffect{}
	deps := &Deps{ExampleEffect: effect.run} // no marker wired -> NopMarker path

	for i := 0; i < 3; i++ {
		tk := asynq.NewTask(task.TypeExampleTask, []byte(`{"name":"legacy"}`))
		if err := deps.HandleExampleTask(context.Background(), tk); err != nil {
			t.Fatalf("legacy handling %d: %v", i, err)
		}
	}
	if got := effect.callCount(); got != 3 {
		t.Fatalf("legacy effect calls = %d, want 3", got)
	}
}

// A marker store error must surface as a handler error so asynq retries.
func TestHandleExampleTaskMarkerErrorPropagates(t *testing.T) {
	deps := &Deps{Dedup: &errMarker{err: errors.New("redis down")}, ExampleEffect: func(context.Context, task.ExamplePayload) error {
		t.Fatal("effect must not run when marker fails")
		return nil
	}}
	tk := exampleTaskWithRequestID(t, "worker-marker-err", "demo")
	if err := deps.HandleExampleTask(context.Background(), tk); err == nil {
		t.Fatal("expected marker error to propagate")
	}
}

type errMarker struct{ err error }

func (m *errMarker) MarkOnce(context.Context, string) (bool, error) { return false, m.err }
func (m *errMarker) ReleaseMarker(context.Context, string) error    { return nil }

// Processing through the registered ServeMux exercises the trace middleware and
// the full handler chain with dedup enabled.
func TestRegisteredMuxDeduplicatesRequestID(t *testing.T) {
	marker := idempotency.NewMemoryStore()
	effect := &countingEffect{}
	deps := &Deps{Dedup: marker, ExampleEffect: effect.run}
	mux := asynq.NewServeMux()
	RegisterHandlers(mux, deps)

	tk1 := exampleTaskWithRequestID(t, "mux-dup-1", "demo")
	tk2 := exampleTaskWithRequestID(t, "mux-dup-1", "demo")
	if err := mux.ProcessTask(context.Background(), tk1); err != nil {
		t.Fatalf("mux process first: %v", err)
	}
	if err := mux.ProcessTask(context.Background(), tk2); err != nil {
		t.Fatalf("mux process duplicate: %v", err)
	}
	if got := effect.callCount(); got != 1 {
		t.Fatalf("mux effect calls = %d, want 1", got)
	}
}
