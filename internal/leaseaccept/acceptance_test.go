package leaseaccept_test

// Acceptance matrix for the workflow executor's lease lifecycle.
//
// Every scenario runs against MemBackend, an in-memory implementation of
// internal/hostcore's storage contract, so the suite needs no SQLite,
// Postgres or any external credential and stays fast and deterministic.
//
// Covered paths (the task's acceptance list):
//  1. TestAcceptance_NormalRunCompletesAndPersists: a job runs to completion
//     and its result is recorded once.
//  2. TestAcceptance_RequeueAfterShutdownDeadlineIsRefundedAndTakenImmediately:
//     graceful shutdown stops claiming; after the deadline a result that
//     still cannot be written is given back with the claim refunded, and a
//     second executor claims the job at once (the long lease has not expired).
//  3. TestAcceptance_HeartbeatNeverSucceedsStopsAndDiscards: a whole lease
//     with no successful heartbeat cancels the step and drops its result; a
//     healthy executor then takes the expired job over and settles it once.
//  4. TestAcceptance_UnstorableResultFailsStepInsteadOfRetrying: a database
//     rejection of the result value turns the step into invalid_output
//     failure; there is no infinite retry and the handler runs once.
//  5. TestAcceptance_ReleaseWriteFailureLeavesJobToLease: a failed give-back
//     write changes nothing; the job stays leased and is only claimable after
//     its lease naturally expires, when another executor settles it.
//
// The cross-cutting invariant - the same job is never settled by two
// executors - is asserted through the committed settlement ledger and the
// event log in every takeover scenario and, deterministically, by
// TestAcceptance_ConcurrentSettleSettlesOnce.

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/deepnoodle-ai/workflow"
	"github.com/deepnoodle-ai/workflow/durable"
	"github.com/deepnoodle-ai/workflow/internal/hostcore"
	"github.com/deepnoodle-ai/workflow/internal/leaseaccept"
	"github.com/deepnoodle-ai/workflow/internal/require"
)

var acceptKinds = workflow.KindMap{"action": nil, "agent": nil}

const oneActionDoc = `{"steps": [{"name": "a", "action": "x"}]}`

// logBuffer collects a worker's slog output for failure diagnostics.
type logBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.Write(p)
	return len(p), nil
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// eventRecorder records the durable.Observer events a worker fires.
type eventRecorder struct {
	mu     sync.Mutex
	events []string
}

func (r *eventRecorder) add(e string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *eventRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

func (r *eventRecorder) count(want string) int {
	n := 0
	for _, e := range r.snapshot() {
		if e == want {
			n++
		}
	}
	return n
}

func (r *eventRecorder) observer() durable.Observer {
	return durable.Observer{
		Claimed:    func(j workflow.Job) { r.add("claimed:" + j.RunID) },
		Settled:    func(j workflow.Job, s durable.Settlement) { r.add(fmt.Sprintf("settled:%s:%s", j.RunID, s.Outcome)) },
		GivenBack:  func(j workflow.Job) { r.add("given_back:" + j.RunID) },
		LeaseLost:  func(j workflow.Job) { r.add("lease_lost:" + j.RunID) },
		Cancelled:  func(j workflow.Job) { r.add("cancelled:" + j.RunID) },
		Abandoned:  func(j workflow.Job) { r.add("abandoned:" + j.RunID) },
		ClaimError: func(error) { r.add("claim_error") },
	}
}

func newAcceptStore() *hostcore.Store {
	return &hostcore.Store{Kinds: acceptKinds, Prefix: "mem"}
}

// newAcceptWorker builds a hostcore.Worker on the in-memory backend with fast
// test defaults. opts tunes fields before Init applies the remaining defaults.
func newAcceptWorker(
	t *testing.T,
	b *leaseaccept.MemBackend,
	store *hostcore.Store,
	id string,
	handler workflow.Handler,
	logs *logBuffer,
	opts ...func(*hostcore.Worker),
) *hostcore.Worker {
	t.Helper()
	if logs == nil {
		logs = &logBuffer{}
	}
	w := &hostcore.Worker{
		Backend:     b,
		Store:       store,
		Prefix:      "mem",
		ID:          id,
		Concurrency: 4,
		Lease:       5 * time.Second,
		Poll:        5 * time.Millisecond,
		MaxClaims:   3,
		Handlers:    map[string]workflow.Handler{"action": handler},
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{
			Level: slog.LevelError,
		})),
	}
	for _, opt := range opts {
		opt(w)
	}
	w.Init()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("worker %s log output:\n%s", id, logs.String())
		}
	})
	return w
}

// startAcceptRun loads doc and starts a run through the real Store policy in
// one backend transaction, exactly as a host would.
func startAcceptRun(
	t *testing.T,
	b *leaseaccept.MemBackend,
	store *hostcore.Store,
	id, doc string,
) *workflow.Definition {
	t.Helper()
	def, err := workflow.Load([]byte(doc), acceptKinds)
	require.NoError(t, err)
	err = b.Write(context.Background(), func(tx hostcore.Tx) error {
		_, err := store.Start(context.Background(), tx, durable.NewRun{ID: id, Definition: def})
		return err
	})
	require.NoError(t, err)
	return def
}

// runAcceptWorker runs w.Run on a cancellable context and stops it at test
// cleanup. Call w.Shutdown explicitly for graceful scenarios.
func runAcceptWorker(t *testing.T, w *hostcore.Worker) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = w.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("worker %s did not stop within 5s of context cancel", w.ID)
		}
	})
	return cancel
}

func waitRunStatus(
	t *testing.T,
	b *leaseaccept.MemBackend,
	runID string,
	want ...workflow.RunStatus,
) *durable.Run {
	t.Helper()
	var r *durable.Run
	require.Eventually(t, func() bool {
		got, err := b.GetRun(context.Background(), runID)
		if err != nil {
			return false
		}
		r = got
		return slices.Contains(want, r.Status)
	}, 10*time.Second, 5*time.Millisecond, "run %s never reached status %v", runID, want)
	return r
}

func completedEvent(c hostcore.Claimed, output string) workflow.Event {
	return workflow.Event{
		Kind:   workflow.EventStepCompleted,
		StepID: c.StepID,
		Output: output,
	}
}

// assertSingleSettlement checks the ledger and event log agree that runID's
// job was settled exactly once, by owner at fence wantFence, with output want.
func assertSingleSettlement(
	t *testing.T,
	b *leaseaccept.MemBackend,
	runID, wantOwner string,
	wantFence int64,
	wantOutput string,
) {
	t.Helper()
	ledger := b.Ledger()
	require.Len(t, ledger, 1, "exactly one committed job deletion")
	require.Equal(t, runID, ledger[0].RunID)
	require.Equal(t, wantOwner, ledger[0].Owner)
	require.Equal(t, wantFence, ledger[0].Fence)
	require.Empty(t, b.JobViews(runID), "the settled job row is gone")
	evs, err := b.Events(context.Background(), runID)
	require.NoError(t, err)
	var completed []workflow.Event
	for _, ev := range evs {
		if ev.Kind == workflow.EventStepCompleted {
			completed = append(completed, ev)
		}
	}
	require.Len(t, completed, 1, "exactly one completion event")
	require.Equal(t, wantOutput, completed[0].Output)
}

func TestAcceptance_NormalRunCompletesAndPersists(t *testing.T) {
	b := leaseaccept.NewMemBackend()
	store := newAcceptStore()
	obs := &eventRecorder{}
	var calls atomic.Int32
	handler := func(ctx context.Context, job workflow.Job) (any, error) {
		calls.Add(1)
		return "done:" + job.RunID, nil
	}
	w := newAcceptWorker(t, b, store, "w-normal", handler, nil,
		func(w *hostcore.Worker) { w.Observer = obs.observer() })
	startAcceptRun(t, b, store, "normal", oneActionDoc)
	runAcceptWorker(t, w)

	r := waitRunStatus(t, b, "normal", workflow.StatusCompleted)
	require.Equal(t, workflow.StatusCompleted, r.Status)
	require.Equal(t, int32(1), calls.Load(), "the handler runs exactly once")

	evs, err := b.Events(context.Background(), "normal")
	require.NoError(t, err)
	require.Len(t, evs, 2, "Start plus the completion event")
	require.Equal(t, workflow.EventStepCompleted, evs[1].Kind)
	require.Equal(t, "done:normal", evs[1].Output)

	steps, err := b.Steps(context.Background(), "normal")
	require.NoError(t, err)
	require.Len(t, steps, 1)
	require.Equal(t, durable.StepCompleted, steps[0].Status)
	require.Equal(t, "done:normal", steps[0].Output)

	require.Len(t, b.Ledger(), 1)
	require.Equal(t, 1, obs.count("settled:normal:completed"))
	require.NoError(t, w.Shutdown(context.Background()))
}

func TestAcceptance_RequeueAfterShutdownDeadlineIsRefundedAndTakenImmediately(t *testing.T) {
	b := leaseaccept.NewMemBackend()
	store1 := newAcceptStore()
	obs1 := &eventRecorder{}
	var w1Calls atomic.Int32
	h1 := func(context.Context, workflow.Job) (any, error) {
		w1Calls.Add(1)
		return "w1-result", nil // the work is done; only its delivery fails
	}
	w1 := newAcceptWorker(t, b, store1, "w1-draining", h1, nil, func(w *hostcore.Worker) {
		w.Lease = 30 * time.Second // far longer than the shutdown window
		w.MaxClaims = 1            // a refunded give-back must not exhaust it
		w.Concurrency = 1
		w.Observer = obs1.observer()
	})
	startAcceptRun(t, b, store1, "requeue", oneActionDoc)

	// Every result write fails with a retryable database error until the
	// shutdown deadline forces the give-back path.
	b.SetWriteHook(func(int64) error { return leaseaccept.ErrDBBusy })
	runAcceptWorker(t, w1)
	require.Eventually(t, func() bool {
		return obs1.count("claimed:requeue") == 1 && b.WriteCalls() >= 2
	}, 5*time.Second, 5*time.Millisecond, "w1 claims and attempts the result write")

	shutCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := w1.Shutdown(shutCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, int32(1), w1Calls.Load())

	// The give-back wrote successfully and refunded the claim: the job is free
	// with claims back to zero and no live lease.
	jobs := b.JobViews("requeue")
	require.Len(t, jobs, 1)
	require.Equal(t, 0, jobs[0].Claims, "a graceful give-back does not count toward MaxClaims")
	require.Equal(t, "", jobs[0].Owner)
	require.True(t, jobs[0].LeaseExpires.IsZero(), "the lease was cleared")
	require.Equal(t, 1, obs1.count("given_back:requeue"))
	require.Equal(t, 0, obs1.count("lease_lost:requeue"))

	// The fault clears and a second executor with the same MaxClaims=1 takes
	// the job immediately - it does not wait for the 30s lease to expire.
	b.SetWriteHook(nil)
	store2 := newAcceptStore()
	obs2 := &eventRecorder{}
	var w2Calls atomic.Int32
	h2 := func(context.Context, workflow.Job) (any, error) {
		w2Calls.Add(1)
		return "w2-final", nil
	}
	w2 := newAcceptWorker(t, b, store2, "w2-takeover", h2, nil, func(w *hostcore.Worker) {
		w.MaxClaims = 1
		w.Observer = obs2.observer()
	})
	runAcceptWorker(t, w2)
	waitRunStatus(t, b, "requeue", workflow.StatusCompleted)
	require.Equal(t, int32(1), w2Calls.Load())

	// The stale executor's result never reached the log; the takeover claim
	// is fence 2 and is the single settlement.
	evs, err := b.Events(context.Background(), "requeue")
	require.NoError(t, err)
	require.Len(t, evs, 2)
	require.Equal(t, "w2-final", evs[1].Output)
	for _, ev := range evs {
		require.NotEqual(t, "w1-result", ev.Output)
	}
	assertSingleSettlement(t, b, "requeue", "w2-takeover", 2, "w2-final")
	require.Equal(t, 1, obs2.count("settled:requeue:completed"))
	require.NoError(t, w2.Shutdown(context.Background()))
}

func TestAcceptance_HeartbeatNeverSucceedsStopsAndDiscards(t *testing.T) {
	b := leaseaccept.NewMemBackend()
	store1 := newAcceptStore()
	// Every Renew fails: the heartbeat has no successful renewal for a whole
	// lease, exactly like a partitioned database.
	b.SetRenewHook(func(hostcore.Lease) error { return leaseaccept.ErrDBPartition })

	obs1 := &eventRecorder{}
	var w1Calls atomic.Int32
	stopped := make(chan struct{})
	var stopOnce sync.Once
	h1 := func(ctx context.Context, job workflow.Job) (any, error) {
		w1Calls.Add(1)
		<-ctx.Done() // the lease-loss callback cancels the step context
		stopOnce.Do(func() { close(stopped) })
		return "w1-discarded-result", nil // even a produced result must be dropped
	}
	w1 := newAcceptWorker(t, b, store1, "w1-partition", h1, nil, func(w *hostcore.Worker) {
		w.Lease = 250 * time.Millisecond
		w.Poll = 5 * time.Millisecond
		w.Concurrency = 1 // its own claim loop has no free slot while the step runs
		w.Observer = obs1.observer()
	})
	startAcceptRun(t, b, store1, "partition", oneActionDoc)
	runAcceptWorker(t, w1)
	require.Eventually(t, func() bool {
		return obs1.count("claimed:partition") == 1
	}, 5*time.Second, 5*time.Millisecond, "w1 claims the partitioned job")

	// Graceful shutdown closes the claim gate at once while the claimed step
	// keeps running with its heartbeats; unlike a hard cancel there is no
	// shutdown deadline here, so the lease-loss cycle runs to its conclusion.
	shutDone := make(chan error, 1)
	go func() { shutDone <- w1.Shutdown(context.Background()) }()

	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the step was not cancelled after a full lease without a successful heartbeat")
	}
	select {
	case err := <-shutDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the shutting-down partitioned worker did not finish")
	}
	require.Equal(t, int32(1), w1Calls.Load())
	require.Equal(t, 1, obs1.count("lease_lost:partition"))
	require.Equal(t, 0, obs1.count("given_back:partition"))

	// The partitioned executor wrote nothing: the run is still running with
	// only its Start event and no settlement ledger entry.
	r, err := b.GetRun(context.Background(), "partition")
	require.NoError(t, err)
	require.Equal(t, workflow.StatusRunning, r.Status)
	evs, err := b.Events(context.Background(), "partition")
	require.NoError(t, err)
	require.Len(t, evs, 1, "no result event from the partitioned worker")
	require.Empty(t, b.Ledger())
	jobs := b.JobViews("partition")
	require.Len(t, jobs, 1)
	require.Equal(t, "w1-partition", jobs[0].Owner)
	require.Equal(t, int64(1), jobs[0].Fence)

	// Time passes (the lease is already at its end) and a healthy executor
	// takes the job over and settles it.
	b.ExpireAllLeases()
	b.SetRenewHook(nil)
	store2 := newAcceptStore()
	obs2 := &eventRecorder{}
	var w2Calls atomic.Int32
	h2 := func(context.Context, workflow.Job) (any, error) {
		w2Calls.Add(1)
		return "w2-final", nil
	}
	w2 := newAcceptWorker(t, b, store2, "w2-healthy", h2, nil,
		func(w *hostcore.Worker) { w.Observer = obs2.observer() })
	runAcceptWorker(t, w2)
	waitRunStatus(t, b, "partition", workflow.StatusCompleted)
	require.Equal(t, int32(1), w2Calls.Load())

	evs2, err := b.Events(context.Background(), "partition")
	require.NoError(t, err)
	require.Len(t, evs2, 2)
	require.Equal(t, "w2-final", evs2[1].Output)
	for _, ev := range evs2 {
		require.NotEqual(t, "w1-discarded-result", ev.Output)
	}
	assertSingleSettlement(t, b, "partition", "w2-healthy", 2, "w2-final")
	require.Equal(t, 1, obs2.count("settled:partition:completed"))
	require.NoError(t, w2.Shutdown(context.Background()))
}

func TestAcceptance_UnstorableResultFailsStepInsteadOfRetrying(t *testing.T) {
	b := leaseaccept.NewMemBackend()
	store := newAcceptStore()
	const maxStoredOutput = 64
	b.SetSettleFault(func(runID string, s hostcore.StepSettle) error {
		// The database explicitly refuses a completed result whose encoded
		// value is too large to store. The invalid_output failure that
		// follows has no output and must not be refused.
		if s.Status == durable.StepCompleted && len(s.Output) > maxStoredOutput {
			return leaseaccept.ErrResultTooLarge
		}
		return nil
	})
	obs := &eventRecorder{}
	var calls atomic.Int32
	handler := func(context.Context, workflow.Job) (any, error) {
		calls.Add(1)
		return strings.Repeat("z", 4096), nil
	}
	w := newAcceptWorker(t, b, store, "w-big", handler, nil,
		func(w *hostcore.Worker) { w.Observer = obs.observer() })
	startAcceptRun(t, b, store, "big", oneActionDoc)
	writesAfterStart := b.WriteCalls()
	runAcceptWorker(t, w)

	r := waitRunStatus(t, b, "big", workflow.StatusFailed)
	require.NotNil(t, r.State.Error)
	require.Equal(t, workflow.ErrorTypeInvalidOutput, r.State.Error.Type)
	require.Equal(t, int32(1), calls.Load(), "the handler is not re-run for a permanent rejection")

	evs, err := b.Events(context.Background(), "big")
	require.NoError(t, err)
	require.Len(t, evs, 2)
	require.Equal(t, workflow.EventStepFailed, evs[1].Kind)
	require.NotNil(t, evs[1].Error)
	require.Equal(t, workflow.ErrorTypeInvalidOutput, evs[1].Error.Type)

	steps, err := b.Steps(context.Background(), "big")
	require.NoError(t, err)
	require.Len(t, steps, 1)
	require.Equal(t, durable.StepFailed, steps[0].Status)
	require.Equal(t, workflow.ErrorTypeInvalidOutput, steps[0].Error.Type)

	// One rejected completion write plus one recorded failure: the worker
	// converted the rejection into a terminal step failure instead of
	// retrying the unstorable result forever.
	require.Equal(t, int64(2), b.WriteCalls()-writesAfterStart)
	require.Len(t, b.Ledger(), 1)
	require.Equal(t, 1, obs.count("settled:big:failed"))
	require.NoError(t, w.Shutdown(context.Background()))
}

func TestAcceptance_ReleaseWriteFailureLeavesJobToNaturalLeaseExpiry(t *testing.T) {
	b := leaseaccept.NewMemBackend()
	store1 := newAcceptStore()
	obs1 := &eventRecorder{}
	var w1Calls atomic.Int32
	h1 := func(context.Context, workflow.Job) (any, error) {
		w1Calls.Add(1)
		return "w1-done", nil // result is ready; delivery keeps failing
	}
	w1 := newAcceptWorker(t, b, store1, "w1-relfail", h1, nil, func(w *hostcore.Worker) {
		w.Lease = 30 * time.Second
		w.MaxClaims = 3
		w.Concurrency = 1
		w.Observer = obs1.observer()
	})
	startAcceptRun(t, b, store1, "relfail", oneActionDoc)

	// Result writes fail retryably, and the give-back write itself fails:
	// the worker must not pretend the job was returned.
	b.SetWriteHook(func(int64) error { return leaseaccept.ErrDBBusy })
	b.SetReleaseHook(func(hostcore.Lease, bool) error { return leaseaccept.ErrDBUnavailable })
	runAcceptWorker(t, w1)
	require.Eventually(t, func() bool {
		return obs1.count("claimed:relfail") == 1 && b.WriteCalls() >= 2
	}, 5*time.Second, 5*time.Millisecond, "w1 claims and starts settling")

	shutCtx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	err := w1.Shutdown(shutCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, int32(1), w1Calls.Load())

	// The failed Release changed nothing: the row still counts the claim, is
	// owned by w1 and carries a lease far in the future.
	jobs := b.JobViews("relfail")
	require.Len(t, jobs, 1)
	require.Equal(t, 1, jobs[0].Claims, "no refund happened because the release write failed")
	require.Equal(t, "w1-relfail", jobs[0].Owner)
	require.False(t, jobs[0].LeaseExpires.IsZero())
	require.True(t, time.Until(jobs[0].LeaseExpires) > 20*time.Second,
		"the lease still has its full duration: %v", jobs[0].LeaseExpires)
	require.Equal(t, 0, obs1.count("given_back:relfail"), "a failed give-back is not reported as GivenBack")
	require.Equal(t, 1, obs1.count("lease_lost:relfail"))

	// Another executor cannot claim the job while the lease is live.
	probeStore := newAcceptStore()
	probe := newAcceptWorker(t, b, probeStore, "w-probe",
		func(context.Context, workflow.Job) (any, error) {
			t.Error("the probe handler must not run while the lease is live")
			return nil, nil
		}, nil)
	probed, err := probe.Claim(context.Background(), 10)
	require.NoError(t, err)
	require.Empty(t, probed, "the job is not claimable before its lease expires")

	// Only natural lease expiry makes the job available again; then a
	// healthy executor claims and settles it exactly once.
	b.ExpireAllLeases()
	b.SetWriteHook(nil)
	b.SetReleaseHook(nil)
	store2 := newAcceptStore()
	obs2 := &eventRecorder{}
	var w2Calls atomic.Int32
	h2 := func(context.Context, workflow.Job) (any, error) {
		w2Calls.Add(1)
		return "w2-recovered", nil
	}
	w2 := newAcceptWorker(t, b, store2, "w2-recover", h2, nil,
		func(w *hostcore.Worker) { w.Observer = obs2.observer() })
	runAcceptWorker(t, w2)
	waitRunStatus(t, b, "relfail", workflow.StatusCompleted)
	require.Equal(t, int32(1), w2Calls.Load())
	assertSingleSettlement(t, b, "relfail", "w2-recover", 2, "w2-recovered")
	require.Equal(t, 1, obs2.count("settled:relfail:completed"))
	require.NoError(t, w2.Shutdown(context.Background()))
}

// TestAcceptance_SettleRetriesRetryableErrorsWithBackoff drives Settle
// directly against a claimed job: the first writes fail with a retryable
// error and the worker backs off and succeeds inside the lease.
func TestAcceptance_SettleRetriesRetryableErrorsWithBackoff(t *testing.T) {
	b := leaseaccept.NewMemBackend()
	store := newAcceptStore()
	startAcceptRun(t, b, store, "blip", oneActionDoc)

	var attempts atomic.Int32
	b.SetWriteHook(func(int64) error {
		if attempts.Add(1) <= 3 {
			return leaseaccept.ErrDBBusy
		}
		return nil
	})
	obs := &eventRecorder{}
	w := newAcceptWorker(t, b, store, "w-blip",
		func(context.Context, workflow.Job) (any, error) { return "unused", nil },
		nil, func(w *hostcore.Worker) { w.Observer = obs.observer() })
	c, err := w.Claim(context.Background(), 1)
	require.NoError(t, err)
	require.Len(t, c, 1)

	settled, err := w.Settle(context.Background(), c[0], c[0].At,
		completedEvent(c[0], "ok"), w.Logger)
	require.NoError(t, err)
	require.True(t, settled)
	require.Equal(t, int32(4), attempts.Load(), "three failures then the committed attempt")
	require.Equal(t, 1, obs.count("settled:blip:completed"))
	assertSingleSettlement(t, b, "blip", "w-blip", 1, "ok")
}

// TestAcceptance_SettleStopsAtLeaseExpiry drives Settle against an
// always-failing write with a short lease: retries stop when the lease runs
// out, the drop is recorded, and no write happens afterwards.
func TestAcceptance_SettleStopsAtLeaseExpiry(t *testing.T) {
	b := leaseaccept.NewMemBackend()
	store := newAcceptStore()
	startAcceptRun(t, b, store, "lease-stop", oneActionDoc)

	b.SetWriteHook(func(int64) error { return leaseaccept.ErrDBBusy })
	obs := &eventRecorder{}
	w := newAcceptWorker(t, b, store, "w-lease",
		func(context.Context, workflow.Job) (any, error) { return "unused", nil },
		nil, func(w *hostcore.Worker) {
			w.Lease = 300 * time.Millisecond
			w.Observer = obs.observer()
		})
	c, err := w.Claim(context.Background(), 1)
	require.NoError(t, err)
	require.Len(t, c, 1)
	claimAt := c[0].At

	begin := time.Now()
	settled, err := w.Settle(context.Background(), c[0], c[0].At,
		completedEvent(c[0], "too-late"), w.Logger)
	require.False(t, settled)
	require.ErrorIs(t, err, leaseaccept.ErrDBBusy)
	// The settle did not run far past the lease plus scheduling slack.
	require.True(t, time.Since(begin) < 3*time.Second, time.Since(begin))
	require.Equal(t, 1, obs.count("lease_lost:lease-stop"))

	// Settle is synchronous: once it returned, no retry write can follow.
	calls := b.WriteCalls()
	time.Sleep(300 * time.Millisecond)
	require.Equal(t, calls, b.WriteCalls(), "no write after the lease expired")

	evs, err := b.Events(context.Background(), "lease-stop")
	require.NoError(t, err)
	require.Len(t, evs, 1, "the undelivered result was never applied")
	jobs := b.JobViews("lease-stop")
	require.Len(t, jobs, 1)
	require.True(t, jobs[0].LeaseExpires.Before(claimAt.Add(5*time.Second)))
}

// TestAcceptance_ConcurrentSettleSettlesOnce is the deterministic double
// settlement check: W1's claim is fenced out by W2's later claim, and both
// settles run concurrently. Exactly one settlement commits and the event log
// and ledger name the same winning fence.
func TestAcceptance_ConcurrentSettleSettlesOnce(t *testing.T) {
	for i := 0; i < 20; i++ {
		t.Run(fmt.Sprintf("iteration-%02d", i), func(t *testing.T) {
			b := leaseaccept.NewMemBackend()
			store1 := newAcceptStore()
			store2 := newAcceptStore()
			runID := fmt.Sprintf("race-%02d", i)
			startAcceptRun(t, b, store1, runID, oneActionDoc)

			w1 := newAcceptWorker(t, b, store1, "w1",
				func(context.Context, workflow.Job) (any, error) { return "one", nil }, nil)
			w2 := newAcceptWorker(t, b, store2, "w2",
				func(context.Context, workflow.Job) (any, error) { return "two", nil }, nil)
			ctx := context.Background()

			c1, err := w1.Claim(ctx, 1)
			require.NoError(t, err)
			require.Len(t, c1, 1)
			b.ExpireAllLeases()
			c2, err := w2.Claim(ctx, 1)
			require.NoError(t, err)
			require.Len(t, c2, 1)
			require.Equal(t, int64(1), c1[0].Fence)
			require.Equal(t, int64(2), c2[0].Fence)

			start := make(chan struct{})
			var wg sync.WaitGroup
			results := make(chan bool, 2)
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				settled, _ := w1.Settle(ctx, c1[0], c1[0].At,
					completedEvent(c1[0], "w1-result"), w1.Logger)
				results <- settled
			}()
			go func() {
				defer wg.Done()
				<-start
				settled, _ := w2.Settle(ctx, c2[0], c2[0].At,
					completedEvent(c2[0], "w2-result"), w2.Logger)
				results <- settled
			}()
			close(start)
			wg.Wait()
			close(results)

			wins := 0
			for settled := range results {
				if settled {
					wins++
				}
			}
			require.Equal(t, 1, wins, "exactly one concurrent settle wins")
			waitRunStatus(t, b, runID, workflow.StatusCompleted)
			assertSingleSettlement(t, b, runID, "w2", 2, "w2-result")
		})
	}
}
