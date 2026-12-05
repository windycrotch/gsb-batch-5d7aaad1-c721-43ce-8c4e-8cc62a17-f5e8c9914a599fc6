package service

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/hibiken/asynq"

	"github.com/arixbit/ginblade/internal/errcode"
	"github.com/arixbit/ginblade/internal/idempotency"
	"github.com/arixbit/ginblade/internal/task"
)

// scriptedQueue is an ExampleQueue fake that records deliveries and can be
// scripted to fail the first N enqueue attempts or block until released.
type scriptedQueue struct {
	mu sync.Mutex

	available bool

	enqueueCalls int
	successCalls int
	payloads     []task.ExamplePayload
	taskIDs      []string

	failFirstN int
	enqueueErr error
	infoID     string
	delay      time.Duration

	entered   chan struct{}
	enterOnce sync.Once
	release   chan struct{}
}

func newScriptedQueue() *scriptedQueue {
	return &scriptedQueue{available: true, infoID: "queue-task-id"}
}

func (q *scriptedQueue) Available() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.available
}

func (q *scriptedQueue) Enqueue(ctx context.Context, t *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	q.mu.Lock()
	q.enqueueCalls++
	var p task.ExamplePayload
	_ = json.Unmarshal(t.Payload(), &p)
	q.payloads = append(q.payloads, p)
	for _, opt := range opts {
		if opt.Type() == asynq.TaskIDOpt {
			q.taskIDs = append(q.taskIDs, opt.Value().(string))
		}
	}
	fail := q.failFirstN > 0
	if fail {
		q.failFirstN--
	}
	delay := q.delay
	entered := q.entered
	release := q.release
	infoID := q.infoID
	err := q.enqueueErr
	q.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if entered != nil {
		q.enterOnce.Do(func() { close(entered) })
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if fail {
		if err == nil {
			err = errors.New("redis connection refused")
		}
		return nil, err
	}
	if err != nil {
		return nil, err
	}

	q.mu.Lock()
	q.successCalls++
	q.mu.Unlock()
	return &asynq.TaskInfo{ID: infoID}, nil
}

func (q *scriptedQueue) snapshot() (calls, successes int, payloads []task.ExamplePayload, taskIDs []string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.enqueueCalls, q.successCalls, append([]task.ExamplePayload(nil), q.payloads...), append([]string(nil), q.taskIDs...)
}

// failingStore is an idempotency.Store whose Claim always errors.
type failingStore struct {
	err error
}

func (f *failingStore) Claim(context.Context, string, string) (bool, *idempotency.Record, error) {
	return false, nil, f.err
}
func (f *failingStore) Complete(context.Context, string, string) error { return nil }
func (f *failingStore) Release(context.Context, string) error          { return nil }
func (f *failingStore) Get(context.Context, string) (*idempotency.Record, error) {
	return nil, nil
}

func requireErrorCode(t *testing.T, err error, want errcode.Error) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error code %d (%s), got nil", want.Code(), want.Reason())
	}
	var ec errcode.Error
	if !errors.As(err, &ec) {
		t.Fatalf("expected errcode.Error, got %T: %v", err, err)
	}
	if ec.Code() != want.Code() {
		t.Fatalf("expected code %d (%s), got %d (%s): %v", want.Code(), want.Reason(), ec.Code(), ec.Reason(), err)
	}
}

func TestEnqueueTaskRejectsMissingOrMalformedRequestID(t *testing.T) {
	cases := []struct {
		name      string
		requestID string
	}{
		{"missing", ""},
		{"blank", "   "},
		{"space", "bad request"},
		{"slash", "a/b"},
		{"backslash", `a\b`},
		{"newline", "a\nb"},
		{"unicode", "请求-1"},
		{"too long", string(make([]byte, idempotency.MaxRequestIDLength+1))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := newScriptedQueue()
			svc := NewExampleService(&mockExampleRepo{}, q)

			_, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{
				Name:      "demo",
				RequestID: tc.requestID,
			})
			requireErrorCode(t, err, errcode.InvalidParams)

			calls, _, _, _ := q.snapshot()
			if calls != 0 {
				t.Fatalf("expected no enqueue for invalid request_id, got %d calls", calls)
			}
		})
	}
}

func TestEnqueueTaskRejectsEmptyName(t *testing.T) {
	q := newScriptedQueue()
	svc := NewExampleService(&mockExampleRepo{}, q)

	_, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{Name: "  ", RequestID: "req-name-empty"})
	requireErrorCode(t, err, errcode.InvalidParams)
	calls, _, _, _ := q.snapshot()
	if calls != 0 {
		t.Fatalf("expected no enqueue for empty name, got %d", calls)
	}
}

// A1: serial duplicate submissions produce exactly one task and identical
// successful results.
func TestEnqueueTaskDuplicateSerialSingleDelivery(t *testing.T) {
	q := newScriptedQueue()
	svc := NewExampleService(&mockExampleRepo{}, q)
	req := &EnqueueExampleTaskReq{Name: "same-name", RequestID: "req-dup-1"}

	first, err := svc.EnqueueTask(context.Background(), req)
	if err != nil {
		t.Fatalf("first EnqueueTask: %v", err)
	}
	second, err := svc.EnqueueTask(context.Background(), req)
	if err != nil {
		t.Fatalf("second EnqueueTask: %v", err)
	}
	if *first != *second {
		t.Fatalf("repeat response differs from first:\nfirst=%+v\nsecond=%+v", *first, *second)
	}
	if !first.Queued || first.RequestID != "req-dup-1" {
		t.Fatalf("unexpected first response: %+v", first)
	}

	calls, successes, payloads, taskIDs := q.snapshot()
	if calls != 1 || successes != 1 {
		t.Fatalf("queue calls=%d successes=%d, want 1/1", calls, successes)
	}
	if len(payloads) != 1 || payloads[0].RequestID != "req-dup-1" || payloads[0].Name != "same-name" {
		t.Fatalf("unexpected payloads: %+v", payloads)
	}
	wantTaskID := idempotency.TaskIDFor("req-dup-1")
	if len(taskIDs) != 1 || taskIDs[0] != wantTaskID {
		t.Fatalf("task IDs = %v, want [%s]", taskIDs, wantTaskID)
	}
	if first.TaskID != "queue-task-id" {
		// The mock returns its configured info ID; production returns the
		// deterministic TaskID because asynq echoes the requested ID.
		t.Fatalf("response TaskID = %q, want mock info id", first.TaskID)
	}
}

// A2: different request ids with the same name are delivered separately.
func TestEnqueueTaskDifferentRequestIDsSameName(t *testing.T) {
	q := newScriptedQueue()
	svc := NewExampleService(&mockExampleRepo{}, q)

	for _, id := range []string{"req-a", "req-b", "req-c"} {
		res, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{Name: "same-name", RequestID: id})
		if err != nil {
			t.Fatalf("EnqueueTask(%s): %v", id, err)
		}
		if !res.Queued {
			t.Fatalf("id %s not queued", id)
		}
	}

	calls, _, payloads, _ := q.snapshot()
	if calls != 3 {
		t.Fatalf("expected 3 enqueue calls for 3 request ids, got %d", calls)
	}
	seen := map[string]bool{}
	for _, p := range payloads {
		seen[p.RequestID] = true
		if p.Name != "same-name" {
			t.Fatalf("name = %q, want same-name", p.Name)
		}
	}
	if len(seen) != 3 {
		t.Fatalf("expected 3 distinct request ids in payloads, got %v", seen)
	}
}

// A5: concurrent submissions of the same request id result in one queue task
// and every caller receives the same successful result.
func TestEnqueueTaskConcurrentSameRequestIDSingleDelivery(t *testing.T) {
	q := newScriptedQueue()
	// Add a tiny delay so contenders routinely observe the pending record.
	q.delay = 2 * time.Millisecond
	svc := NewExampleService(&mockExampleRepo{}, q)

	const n = 64
	var wg sync.WaitGroup
	results := make(chan *EnqueueExampleTaskRes, n)
	errs := make(chan error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{
				Name:      "concurrent-name",
				RequestID: "req-concurrent-1",
			})
			if err != nil {
				errs <- err
				return
			}
			results <- res
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent EnqueueTask error: %v", err)
	}

	var first *EnqueueExampleTaskRes
	count := 0
	for res := range results {
		count++
		if first == nil {
			first = res
		} else if *res != *first {
			t.Fatalf("concurrent responses inconsistent: %+v vs %+v", *res, *first)
		}
	}
	if count != n {
		t.Fatalf("expected %d results, got %d", n, count)
	}

	calls, successes, _, taskIDs := q.snapshot()
	if calls != 1 {
		t.Fatalf("expected exactly 1 enqueue call under concurrency, got %d", calls)
	}
	if successes != 1 {
		t.Fatalf("expected exactly 1 successful delivery, got %d", successes)
	}
	if len(taskIDs) != 1 || taskIDs[0] != idempotency.TaskIDFor("req-concurrent-1") {
		t.Fatalf("unexpected deterministic task ids: %v", taskIDs)
	}
}

// A4: a failed delivery releases the request id; after recovery the same id
// submits successfully and exactly one task is delivered.
func TestEnqueueTaskFailureThenRetryReusesRequestID(t *testing.T) {
	t.Run("enqueue error", func(t *testing.T) {
		q := newScriptedQueue()
		q.failFirstN = 1
		svc := NewExampleService(&mockExampleRepo{}, q)
		req := &EnqueueExampleTaskReq{Name: "retry-name", RequestID: "req-retry-1"}

		_, err := svc.EnqueueTask(context.Background(), req)
		requireErrorCode(t, err, errcode.QueueError)

		res, err := svc.EnqueueTask(context.Background(), req)
		if err != nil {
			t.Fatalf("retry after recovery: %v", err)
		}
		if !res.Queued {
			t.Fatal("expected queued result on retry")
		}

		calls, successes, payloads, _ := q.snapshot()
		if calls != 2 {
			t.Fatalf("expected 2 enqueue attempts (1 failed + 1 retry), got %d", calls)
		}
		if successes != 1 {
			t.Fatalf("expected exactly 1 successful task, got %d", successes)
		}
		if len(payloads) != 2 || payloads[1].RequestID != "req-retry-1" {
			t.Fatalf("retry payload mismatch: %+v", payloads)
		}

		// A third duplicate after success must not deliver again.
		third, err := svc.EnqueueTask(context.Background(), req)
		if err != nil {
			t.Fatalf("post-retry duplicate: %v", err)
		}
		if !third.Queued || third.RequestID != "req-retry-1" {
			t.Fatalf("unexpected replay result: %+v", third)
		}
		calls, successes, _, _ = q.snapshot()
		if calls != 2 || successes != 1 {
			t.Fatalf("duplicate after success changed delivery counts: calls=%d successes=%d", calls, successes)
		}
	})

	t.Run("queue unavailable", func(t *testing.T) {
		q := newScriptedQueue()
		q.available = false
		svc := NewExampleService(&mockExampleRepo{}, q)
		req := &EnqueueExampleTaskReq{Name: "retry-name", RequestID: "req-retry-unavail"}

		_, err := svc.EnqueueTask(context.Background(), req)
		requireErrorCode(t, err, errcode.QueueUnavailable)

		q.mu.Lock()
		q.available = true
		q.mu.Unlock()

		res, err := svc.EnqueueTask(context.Background(), req)
		if err != nil {
			t.Fatalf("retry after queue recovery: %v", err)
		}
		if !res.Queued {
			t.Fatal("expected queued after recovery")
		}
		calls, successes, _, _ := q.snapshot()
		if calls != 1 || successes != 1 {
			t.Fatalf("expected one delivery after recovery, got calls=%d successes=%d", calls, successes)
		}
	})
}

func TestEnqueueTaskStoreClaimFailureReturnsQueueError(t *testing.T) {
	svc := NewExampleService(&mockExampleRepo{}, newScriptedQueue()).
		WithIdempotencyStore(&failingStore{err: errors.New("redis down")})

	_, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{Name: "x", RequestID: "req-store-fail"})
	requireErrorCode(t, err, errcode.QueueError)
}

// A6 (service/gate level): once shutdown closes the gate, new submissions are
// rejected as not-delivered; an in-flight submission already inside delivery is
// allowed to finish and returns a consistent success.
func TestEnqueueTaskShutdownGateDrainsInFlight(t *testing.T) {
	q := newScriptedQueue()
	q.entered = make(chan struct{})
	q.release = make(chan struct{})

	gate := NewSubmitGate()
	svc := NewExampleService(&mockExampleRepo{}, q).WithSubmitGate(gate)

	inFlightErr := make(chan error, 1)
	inFlightRes := make(chan *EnqueueExampleTaskRes, 1)
	go func() {
		res, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{
			Name:      "drain-name",
			RequestID: "req-drain-inflight",
		})
		if err != nil {
			inFlightErr <- err
			return
		}
		inFlightRes <- res
	}()

	select {
	case <-q.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight enqueue did not start")
	}

	// Shutdown begins while the first submission is blocked inside delivery.
	gate.Close()

	// A new submission after the gate closed must be explicitly rejected and
	// must not reach the queue.
	_, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{
		Name:      "drain-name",
		RequestID: "req-drain-after-close",
	})
	requireErrorCode(t, err, errcode.ServiceShuttingDown)

	callsWhileBlocked, _, _, _ := q.snapshot()
	if callsWhileBlocked != 1 {
		t.Fatalf("expected only the in-flight enqueue, got %d calls", callsWhileBlocked)
	}

	// Allow the in-flight delivery to complete.
	close(q.release)

	select {
	case res := <-inFlightRes:
		if !res.Queued || res.RequestID != "req-drain-inflight" {
			t.Fatalf("in-flight result inconsistent with delivery: %+v", res)
		}
	case err := <-inFlightErr:
		t.Fatalf("in-flight submission failed during drain: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight submission did not complete after release")
	}

	gate.Wait()

	// After drain, submissions remain rejected.
	_, err = svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{
		Name:      "drain-name",
		RequestID: "req-drain-after-close-2",
	})
	requireErrorCode(t, err, errcode.ServiceShuttingDown)

	calls, successes, _, _ := q.snapshot()
	if calls != 1 || successes != 1 {
		t.Fatalf("drain produced calls=%d successes=%d, want 1/1", calls, successes)
	}
}

func TestSubmitGateAdmitCloseAndWait(t *testing.T) {
	g := NewSubmitGate()
	if !g.Enter() {
		t.Fatal("fresh gate should admit")
	}
	if g.Closed() {
		t.Fatal("fresh gate should be open")
	}
	g.Leave()

	g.Close()
	if g.Closed() != true {
		t.Fatal("gate should be closed after Close")
	}
	if g.Enter() {
		t.Fatal("closed gate must reject Enter")
	}

	// Wait must not block once all admitted entries left.
	done := make(chan struct{})
	go func() { g.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Wait blocked after Leave")
	}
}

func TestEnqueueTaskConflictWithExistingQueueTaskConverges(t *testing.T) {
	q := newScriptedQueue()
	q.enqueueErr = asynq.ErrTaskIDConflict
	// The conflict path treats the task as already delivered; the store is the
	// default memory store and Complete succeeds.
	svc := NewExampleService(&mockExampleRepo{}, q)

	res, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{Name: "x", RequestID: "req-conflict"})
	if err != nil {
		t.Fatalf("conflict should converge to success, got %v", err)
	}
	if !res.Queued || res.TaskID != idempotency.TaskIDFor("req-conflict") {
		t.Fatalf("unexpected conflict result: %+v", res)
	}
	// Replay via the completed record must not call the queue again.
	res2, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{Name: "x", RequestID: "req-conflict"})
	if err != nil {
		t.Fatalf("replay after conflict: %v", err)
	}
	if *res != *res2 {
		t.Fatalf("conflict result %+v differs from replay %+v", *res, *res2)
	}
	calls, _, _, _ := q.snapshot()
	if calls != 1 {
		t.Fatalf("expected one queue attempt, got %d", calls)
	}
}
