package engine

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/RealZimboGuy/gopherflow/internal/config"
	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/core"
	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/domain"
	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/models"
)

func lowCalls(calls []claimCall) []claimCall {
	var out []claimCall
	for _, c := range calls {
		if c.priority == models.PriorityLow {
			out = append(out, c)
		}
	}
	return out
}

// TestPollLowQuotaBoundaries pins the deterministic result of the low-priority quota at the
// dispatch decision point for the boundary percentages: 0 pauses low work, 1 keeps a floor of
// one, 100 and above remove the cap (the worker/queue slots are the only remaining bound), and
// zero workers grants no low slot.
func TestPollLowQuotaBoundaries(t *testing.T) {
	cases := []struct {
		name         string
		workers      string
		percent      string
		wantLowCalls int // number of low-priority claim calls expected
		wantLimit    int // limit of the (single) low claim; ignored when wantLowCalls == 0
	}{
		{name: "percent zero pauses low", workers: "4", percent: "0", wantLowCalls: 0},
		{name: "percent negative pauses low", workers: "4", percent: "-10", wantLowCalls: 0},
		{name: "percent one floors at one", workers: "4", percent: "1", wantLowCalls: 1, wantLimit: 1},
		{name: "percent fifty halves", workers: "4", percent: "50", wantLowCalls: 1, wantLimit: 2},
		{name: "percent hundred uncapped", workers: "4", percent: "100", wantLowCalls: 1, wantLimit: 8},
		{name: "percent over hundred uncapped", workers: "4", percent: "150", wantLowCalls: 1, wantLimit: 8},
		{name: "zero workers grants no low slot", workers: "0", percent: "50", wantLowCalls: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.ENGINE_BATCH_SIZE, "8")
			t.Setenv(config.ENGINE_EXECUTOR_SIZE, tc.workers)
			t.Setenv(config.ENGINE_LOW_PRIORITY_MAX_PERCENT, tc.percent)

			var calls []claimCall
			// Only low work is due; the normal claim returns zero rows and leaves every slot free.
			wm := pollManager(t, 8, map[int]int{models.PriorityLow: 50}, &calls)
			wm.pollAndRunWorkflows(context.Background())

			lc := lowCalls(calls)
			if len(lc) != tc.wantLowCalls {
				t.Fatalf("low claim calls = %v, want %d (all calls: %v)", lc, tc.wantLowCalls, calls)
			}
			if tc.wantLowCalls > 0 && lc[0].limit != tc.wantLimit {
				t.Errorf("low claim limit = %d, want %d", lc[0].limit, tc.wantLimit)
			}
		})
	}
}

// TestLowQuotaCountsQueuedAndRunning proves the quota is held continuously from claim through
// queue wait and execution: a low workflow that is running still counts, and only finishRun
// (after the state completes) returns its slot.
func TestLowQuotaCountsQueuedAndRunning(t *testing.T) {
	t.Setenv(config.ENGINE_BATCH_SIZE, "8")
	t.Setenv(config.ENGINE_EXECUTOR_SIZE, "4") // cap = 2 at 50%
	t.Setenv(config.ENGINE_LOW_PRIORITY_MAX_PERCENT, "50")

	var calls []claimCall
	wm := pollManager(t, 8, map[int]int{models.PriorityLow: 50}, &calls)

	// 9001 was claimed by a previous poll and a worker has started running it.
	wm.hold(9001)
	wm.markLow(9001)
	wm.markRunning(9001)
	if got := wm.lowHeld(); got != 1 {
		t.Fatalf("lowHeld with one running = %d, want 1", got)
	}

	wm.pollAndRunWorkflows(context.Background())
	lc := lowCalls(calls)
	if len(lc) != 1 || lc[0].limit != 1 {
		t.Fatalf("poll with one low running made low claims %v; want one claim limited to 1 (cap 2 - held 1)", lc)
	}
	// The mock handed out id 101; it is now queued (no workers run in this test) and still counted.
	if got := wm.lowHeld(); got != 2 {
		t.Fatalf("lowHeld after claim = %d, want 2 (running 9001 + queued 101)", got)
	}
	if !wm.isRunning(9001) {
		t.Error("the running low workflow lost its running marker")
	}

	// The running workflow finishes: its slot is released even though the queued one keeps waiting.
	wm.finishRun(9001)
	if got := wm.lowHeld(); got != 1 {
		t.Fatalf("lowHeld after the running one finished = %d, want 1 (queued 101)", got)
	}

	// The freed quota slot allows exactly one more low claim.
	calls = nil
	wm.pollAndRunWorkflows(context.Background())
	lc = lowCalls(calls)
	if len(lc) != 1 || lc[0].limit != 1 {
		t.Fatalf("poll after a finish made low claims %v; want one claim limited to 1", lc)
	}
	if got := wm.lowHeld(); got != 2 {
		t.Fatalf("lowHeld after second claim = %d, want 2 (queued 101 + 102)", got)
	}

	// Starting the queued workflow moves it to running but does not change the quota count.
	wm.markRunning(101)
	if got := wm.lowHeld(); got != 2 {
		t.Errorf("lowHeld while 101 runs = %d, want 2", got)
	}
	wm.finishRun(101)
	if got := wm.lowHeld(); got != 1 {
		t.Errorf("lowHeld after 101 finished = %d, want 1 (102 still queued)", got)
	}
	wm.finishRun(102)
	if got := wm.lowHeld(); got != 0 {
		t.Errorf("lowHeld after all finished = %d, want 0", got)
	}
}

// TestClaimErrorDoesNotLeaveInFlight proves ids offered to the beforeClaim callback are held only
// until the claim result is known: when the repository call fails, every offered id is removed
// from the local in-flight set instead of lingering as a phantom hold.
func TestClaimErrorDoesNotLeaveInFlight(t *testing.T) {
	actionsSaved := false
	repo := &MockWorkflowRepo{
		ClaimPendingWorkflowsFunc: func(executorID int64, group string, types []string, priority int, limit int, beforeClaim func([]int64)) (*[]domain.Workflow, error) {
			if beforeClaim != nil {
				beforeClaim([]int64{701, 702, 703})
			}
			return nil, errors.New("database connection reset")
		},
	}
	actionRepo := &MockWorkflowActionRepo{SaveFunc: func(a *domain.WorkflowAction) (int64, error) {
		actionsSaved = true
		return 1, nil
	}}
	registry := map[string]func() core.Workflow{"A": func() core.Workflow { return &MockWorkflow{} }}
	wm := NewWorkflowManager(repo, actionRepo, nil, nil, nil, &registry, nil)
	wm.queue = make(chan core.Workflow, 4)

	if n := wm.claim(context.Background(), models.PriorityNormal, 3); n != 0 {
		t.Fatalf("claim returned %d, want 0 on error", n)
	}
	wm.inFlightMu.Lock()
	n := len(wm.inFlight)
	wm.inFlightMu.Unlock()
	if n != 0 {
		t.Errorf("inFlight has %d entries after a failed claim, want 0", n)
	}
	for _, id := range []int64{701, 702, 703} {
		if wm.holding(id) {
			t.Errorf("failed-claim id %d is still held", id)
		}
	}
	if actionsSaved {
		t.Error("a failed claim wrote a workflow action")
	}
}

// TestPollSkipsAfterDrainLatched proves the shutdown latch makes every later poll a no-op even if
// the poll loop is invoked directly (a ticker/wakeup racing cancellation), so the engine never
// accepts new claims after shutdown starts.
func TestPollSkipsAfterDrainLatched(t *testing.T) {
	t.Setenv(config.ENGINE_SHUTDOWN_TIMEOUT, "2s")
	claims := 0
	repo := &MockWorkflowRepo{
		ClaimPendingWorkflowsFunc: func(executorID int64, group string, types []string, priority int, limit int, beforeClaim func([]int64)) (*[]domain.Workflow, error) {
			claims++
			return &[]domain.Workflow{}, nil
		},
	}
	wm := NewWorkflowManager(repo, &MockWorkflowActionRepo{}, nil, nil, nil, &map[string]func() core.Workflow{}, nil)
	wm.queue = make(chan core.Workflow, 4)

	// A cancelled context is enough even before the latch is set.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	wm.pollAndRunWorkflows(ctx)
	if claims != 0 {
		t.Fatalf("poll with cancelled context made %d claim calls, want 0", claims)
	}

	// drain with no workers and executorID 0 returns immediately and latches the closed state.
	wm.drain()
	select {
	case <-wm.Done():
	case <-time.After(time.Second):
		t.Fatal("drain did not close Done")
	}
	wm.pollAndRunWorkflows(context.Background())
	wm.pollAndRunWorkflows(context.Background())
	if claims != 0 {
		t.Errorf("poll after drain made %d claim calls, want 0", claims)
	}
}

// TestDrainEmptiesInFlightMaps is the white-box counterpart of the observable shutdown checks: once
// drain has waited for the running state and handed back the queued ones, both the general and the
// low-priority in-flight sets are zero.
func TestDrainEmptiesInFlightMaps(t *testing.T) {
	t.Setenv(config.ENGINE_SHUTDOWN_TIMEOUT, "5s")
	repo := &shutdownRepo{states: map[int64]string{}}
	wm := newShutdownManager(repo)
	ctx, cancel := context.WithCancel(context.Background())
	wm.startWorkers(ctx, 1)

	b1 := newBlocking(1)
	b2 := newBlocking(2)
	wm.hold(1)
	wm.markLow(1) // the running workflow is low priority: its quota entry must also be cleared
	wm.queue <- b1
	wm.hold(2)
	wm.markLow(2) // the queued workflow is low priority
	wm.queue <- b2
	waitStarted(t, b1)
	if !wm.isRunning(1) {
		t.Fatal("workflow 1 should be marked running")
	}

	cancel()
	go wm.drain()
	time.Sleep(100 * time.Millisecond)
	close(b1.release)

	select {
	case <-wm.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("Done() did not close after the running state finished")
	}

	wm.inFlightMu.Lock()
	general, low := len(wm.inFlight), len(wm.lowInFlight)
	wm.inFlightMu.Unlock()
	if general != 0 || low != 0 {
		t.Errorf("after drain inFlight=%d lowInFlight=%d; want 0 and 0", general, low)
	}
}

// TestRepairStuckWorkflowsLockMutex pins the repair-vs-claim/repair mutual-exclusion decision at the
// unit level: a row whose conditional lock is lost (another repair node, a claim, or a finishing run
// touched it first) produces no REPAIRED action and no reschedule writes, while the locked row goes
// through the full repair sequence exactly once.
func TestRepairStuckWorkflowsLockMutex(t *testing.T) {
	var repaired []int64
	var nextActivated []int64
	var cleared []int64
	old := time.Now().Add(-10 * time.Minute)
	repo := &MockWorkflowRepo{
		FindStuckWorkflowsFunc: func(minutesRepair, group string, limit int) (*[]domain.Workflow, error) {
			return &[]domain.Workflow{
				{ID: 1, Status: "SCHEDULED", ExecutorID: sql.NullString{String: "999", Valid: true}, Modified: old},
				{ID: 2, Status: "SCHEDULED", ExecutorID: sql.NullString{String: "998", Valid: true}, Modified: old},
			}, nil
		},
		LockWorkflowByModifiedFunc: func(id int64, modified time.Time) bool { return id == 1 },
		UpdateNextActivationSpecificFunc: func(id int64, next time.Time) error {
			nextActivated = append(nextActivated, id)
			return nil
		},
		ClearExecutorIdFunc: func(id int64) error {
			cleared = append(cleared, id)
			return nil
		},
	}
	actionRepo := &MockWorkflowActionRepo{SaveFunc: func(a *domain.WorkflowAction) (int64, error) {
		if a.Type == "REPAIRED" {
			repaired = append(repaired, a.WorkflowID)
		}
		return 1, nil
	}}
	wm := NewWorkflowManager(repo, actionRepo, nil, nil, nil, &map[string]func() core.Workflow{}, nil)
	wm.executorID = 5

	wm.repairStuckWorkflows(context.Background())

	if len(repaired) != 1 || repaired[0] != 1 {
		t.Errorf("REPAIRED actions for %v, want [1] (only the locked row)", repaired)
	}
	if len(nextActivated) != 1 || nextActivated[0] != 1 {
		t.Errorf("next-activation updates for %v, want [1]", nextActivated)
	}
	if len(cleared) != 1 || cleared[0] != 1 {
		t.Errorf("executor clears for %v, want [1]", cleared)
	}
}

// TestRepairStuckWorkflowsFindErrorIsSafe ensures a failing stuck-workflow query is logged and the
// pass returns without panicking or writing repair history.
func TestRepairStuckWorkflowsFindErrorIsSafe(t *testing.T) {
	saves := 0
	repo := &MockWorkflowRepo{
		FindStuckWorkflowsFunc: func(string, string, int) (*[]domain.Workflow, error) {
			return nil, errors.New("database unavailable")
		},
	}
	actionRepo := &MockWorkflowActionRepo{SaveFunc: func(*domain.WorkflowAction) (int64, error) {
		saves++
		return 1, nil
	}}
	wm := NewWorkflowManager(repo, actionRepo, nil, nil, nil, &map[string]func() core.Workflow{}, nil)
	wm.repairStuckWorkflows(context.Background())
	if saves != 0 {
		t.Errorf("repair wrote %d actions after the stuck query failed, want 0", saves)
	}
}
