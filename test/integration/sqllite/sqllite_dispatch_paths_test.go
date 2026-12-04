package sqllite

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/RealZimboGuy/gopherflow/internal/config"
	"github.com/RealZimboGuy/gopherflow/internal/engine"
	"github.com/RealZimboGuy/gopherflow/internal/repository"
	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/core"
	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/domain"
	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/models"
	"github.com/RealZimboGuy/gopherflow/test/integration/common"
)

// waitSQLCount polls a scalar count query until it reaches want or the deadline.
func waitSQLCount(t *testing.T, db *sql.DB, query string, want int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	var got int
	for time.Now().Before(deadline) {
		if err := db.QueryRow(query).Scan(&got); err == nil && got >= want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s: last count %d, want %d", query, got, want)
}

func sqlCount(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("count query %q: %v", query, err)
	}
	return n
}

// gateSet gives each GateWorkflow instance a channel its Init blocks on, so a test can hold
// specific workflows in the running state and release them at a deterministic moment.
type gateSet struct {
	mu sync.Mutex
	ch map[int64]chan struct{}
}

func newGateSet(ids ...int64) *gateSet {
	g := &gateSet{ch: make(map[int64]chan struct{}, len(ids))}
	for _, id := range ids {
		g.ch[id] = make(chan struct{})
	}
	return g
}

func (g *gateSet) wait(id int64) <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ch[id]
}

func (g *gateSet) releaseAll() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, ch := range g.ch {
		select {
		case <-ch:
			// already closed
		default:
			close(ch)
		}
	}
}

// GateWorkflow stays in Init until its gate is closed, then moves to Done and finishes.
type GateWorkflow struct {
	core.BaseWorkflow
	gates *gateSet
}

func (w *GateWorkflow) InitialState() string                 { return "Init" }
func (w *GateWorkflow) Description() string                  { return "blocks on a test gate" }
func (w *GateWorkflow) GetWorkflowData() *domain.Workflow    { return w.WorkflowState }
func (w *GateWorkflow) GetStateVariables() map[string]string { return w.StateVariables }
func (w *GateWorkflow) GetRetryConfig() models.RetryConfig {
	return models.RetryConfig{MaxRetryCount: 0, RetryIntervalMin: time.Second, RetryIntervalMax: time.Second}
}
func (w *GateWorkflow) StateTransitions() map[string][]string {
	return map[string][]string{"Init": {"Done"}}
}
func (w *GateWorkflow) GetAllStates() []models.WorkflowState {
	return []models.WorkflowState{
		{Name: "Init", StateType: models.StateStart},
		{Name: "Done", StateType: models.StateEnd},
	}
}
func (w *GateWorkflow) Init(ctx context.Context) (*models.NextState, error) {
	if ch := w.gates.wait(w.GetWorkflowData().ID); ch != nil {
		<-ch
	}
	return &models.NextState{Name: "Done"}, nil
}

func gateRegistry(gates *gateSet) map[string]func() core.Workflow {
	return map[string]func() core.Workflow{
		"GateWorkflow": func() core.Workflow { return &GateWorkflow{gates: gates} },
	}
}

func insertDispatchRow(t *testing.T, repo *repository.WorkflowRepository, ext, status string,
	executorID sql.NullString, modified, activation time.Time) int64 {
	t.Helper()
	wf := &domain.Workflow{
		Status:         status,
		Created:        modified,
		Modified:       modified,
		NextActivation: sql.NullTime{Time: activation, Valid: true},
		ExecutorID:     executorID,
		ExecutorGroup:  "default",
		WorkflowType:   "InstantWorkflow",
		ExternalID:     ext,
		BusinessKey:    "bk",
		State:          "Init",
		Priority:       models.PriorityNormal,
	}
	id, err := repo.Save(wf)
	if err != nil {
		t.Fatalf("insert %s: %v", ext, err)
	}
	return id
}

// TestSQLiteTwoNodesNeverDoubleRun polls one local SQLite database with two engines at once. Every
// due workflow must finish and be claimed/executed exactly once. The MySQL/Postgres suites run the
// heavier 200-workflow version via common.CheckTwoNodesNeverDoubleRun with containers; this SQLite
// variant keeps the same ledger invariants at a scale that stays fast on a loaded Windows host.
func TestSQLiteTwoNodesNeverDoubleRun(t *testing.T) {
	RunTestWithSetup(t, func(t *testing.T, port int) {
		db := openClaimDB(t)
		repo := repository.NewWorkflowRepository(db, core.NewRealClock())

		t.Setenv(config.ENGINE_EXECUTOR_SIZE, "4")
		t.Setenv(config.ENGINE_BATCH_SIZE, "10")
		t.Setenv(config.ENGINE_STUCK_WORKFLOWS_INTERVAL, "1h")
		t.Setenv(config.ENGINE_ORPHAN_WORKFLOWS_INTERVAL, "1h")

		const n = 60
		now := time.Now().UTC()
		for i := 0; i < n; i++ {
			insertDispatchRow(t, repo, fmt.Sprintf("two-node-%d", i), "NEW", sql.NullString{},
				now.Add(-time.Minute), now.Add(-time.Minute))
		}
		registry := map[string]func() core.Workflow{
			"InstantWorkflow": func() core.Workflow { return &common.InstantWorkflow{} },
		}
		ctxA, cancelA := context.WithCancel(context.Background())
		ctxB, cancelB := context.WithCancel(context.Background())
		wmA := common.StartBareEngine(ctxA, db, registry)
		wmB := common.StartBareEngine(ctxB, db, registry)
		defer func() {
			cancelA()
			cancelB()
			for name, wm := range map[string]*engine.WorkflowManager{"A": wmA, "B": wmB} {
				select {
				case <-wm.Done():
				case <-time.After(20 * time.Second):
					t.Errorf("node %s did not stop within 20s", name)
				}
			}
		}()

		waitSQLCount(t, db, `SELECT COUNT(*) FROM workflow WHERE workflow_type = 'InstantWorkflow' AND status = 'FINISHED'`, n, 180*time.Second)

		if finished := sqlCount(t, db, `SELECT COUNT(*) FROM workflow WHERE workflow_type = 'InstantWorkflow' AND status = 'FINISHED'`); finished != n {
			t.Errorf("finished = %d, want %d", finished, n)
		}
		// One SCHEDULED claim per workflow: the atomic claim path must hand each row to one node only.
		if doubleClaims := sqlCount(t, db, `SELECT COUNT(*) FROM (SELECT workflow_id FROM workflow_actions WHERE type = 'SCHEDULED' GROUP BY workflow_id HAVING COUNT(*) > 1)`); doubleClaims != 0 {
			t.Errorf("%d workflows were claimed more than once", doubleClaims)
		}
		// One EXECUTING start per workflow: no duplicate execution under concurrent polling.
		if doubleRuns := sqlCount(t, db, `SELECT COUNT(*) FROM (SELECT workflow_id FROM workflow_actions WHERE type = 'EXECUTING' GROUP BY workflow_id HAVING COUNT(*) > 1)`); doubleRuns != 0 {
			t.Errorf("%d workflows were executed more than once", doubleRuns)
		}
		if ran := sqlCount(t, db, `SELECT COUNT(DISTINCT workflow_id) FROM workflow_actions WHERE type = 'EXECUTING'`); ran != n {
			t.Errorf("%d distinct workflows executed, want %d", ran, n)
		}
	})
}

// TestShutdownHandsQueuedWorkToAnotherNode drives the shutdown path with a real engine and a real
// SQLite database: with 2 workers and 5 gated workflows, two are running when shutdown starts.
// Cancelling drains the running states (their gates are released) and hands the three claimed-but-
// unstarted rows back (IN_PROGRESS, no executor). A second node then claims and finishes all five,
// and the action ledger shows every workflow executed exactly once.
func TestShutdownHandsQueuedWorkToAnotherNode(t *testing.T) {
	RunTestWithSetup(t, func(t *testing.T, port int) {
		db := openClaimDB(t)
		repo := repository.NewWorkflowRepository(db, core.NewRealClock())

		t.Setenv(config.ENGINE_EXECUTOR_SIZE, "2")
		t.Setenv(config.ENGINE_BATCH_SIZE, "10")
		t.Setenv(config.ENGINE_LOW_PRIORITY_MAX_PERCENT, "50")
		t.Setenv(config.ENGINE_SHUTDOWN_TIMEOUT, "15s")
		t.Setenv(config.ENGINE_STUCK_WORKFLOWS_INTERVAL, "1h")
		t.Setenv(config.ENGINE_ORPHAN_WORKFLOWS_INTERVAL, "1h")

		const n = 5
		now := time.Now().UTC()
		var ids []int64
		for i := 0; i < n; i++ {
			wf := &domain.Workflow{
				Status:         "NEW",
				Created:        now,
				Modified:       now,
				NextActivation: sql.NullTime{Time: now.Add(-time.Minute), Valid: true},
				ExecutorGroup:  "default",
				WorkflowType:   "GateWorkflow",
				ExternalID:     fmt.Sprintf("handoff-%d", i),
				BusinessKey:    "bk",
				State:          "Init",
				Priority:       models.PriorityNormal,
			}
			id, err := repo.Save(wf)
			if err != nil {
				t.Fatalf("insert handoff-%d: %v", i, err)
			}
			ids = append(ids, id)
		}
		gates := newGateSet(ids...)
		registry := gateRegistry(gates)

		ctxA, cancelA := context.WithCancel(context.Background())
		wmA := common.StartBareEngine(ctxA, db, registry)

		// Exactly the two workers pick the first two rows and block inside their gated Init.
		waitSQLCount(t, db, `SELECT COUNT(*) FROM workflow WHERE workflow_type = 'GateWorkflow' AND status = 'EXECUTING'`, 2, 15*time.Second)

		// Begin shutdown and let the running states finish by opening their gates.
		cancelA()
		gates.releaseAll()

		select {
		case <-wmA.Done():
		case <-time.After(30 * time.Second):
			t.Fatal("node A did not finish draining within 30s")
		}

		// Observable shutdown outcome: two ran to FINISHED on A, the other three were handed back
		// with no executor and are due for another node. Nothing is left held by A.
		if got := sqlCount(t, db, `SELECT COUNT(*) FROM workflow WHERE workflow_type = 'GateWorkflow' AND status = 'FINISHED'`); got != 2 {
			t.Errorf("after A shutdown: %d FINISHED, want 2 (the two running states)", got)
		}
		if got := sqlCount(t, db, `SELECT COUNT(*) FROM workflow WHERE workflow_type = 'GateWorkflow' AND status = 'IN_PROGRESS' AND executor_id IS NULL`); got != 3 {
			t.Errorf("after A shutdown: %d handed-back IN_PROGRESS rows without executor, want 3", got)
		}
		if got := sqlCount(t, db, `SELECT COUNT(*) FROM workflow WHERE workflow_type = 'GateWorkflow' AND executor_id IS NOT NULL`); got != 0 {
			t.Errorf("after A shutdown: %d rows still carry an executor id, want 0", got)
		}
		if got := sqlCount(t, db, `SELECT COUNT(*) FROM workflow WHERE workflow_type = 'GateWorkflow' AND status IN ('SCHEDULED','EXECUTING','LOCK')`); got != 0 {
			t.Errorf("after A shutdown: %d rows left in a claimed/running/lock status", got)
		}

		// Node B is a fresh process-level node on the same database. The gates are already open, so
		// it runs the handed-back work (and would re-run nothing of A's finished rows).
		ctxB, cancelB := context.WithCancel(context.Background())
		wmB := common.StartBareEngine(ctxB, db, registry)
		defer func() {
			cancelB()
			select {
			case <-wmB.Done():
			case <-time.After(20 * time.Second):
				t.Error("node B did not stop within 20s")
			}
		}()

		waitSQLCount(t, db, `SELECT COUNT(*) FROM workflow WHERE workflow_type = 'GateWorkflow' AND status = 'FINISHED'`, n, 40*time.Second)

		// The ledger is the proof of no duplicate execution: one EXECUTING start per workflow and
		// no workflow with two EXECUTING actions.
		if doubles := sqlCount(t, db, `SELECT COUNT(*) FROM (SELECT workflow_id FROM workflow_actions WHERE type = 'EXECUTING' GROUP BY workflow_id HAVING COUNT(*) > 1)`); doubles != 0 {
			t.Errorf("%d workflows were executed more than once across A and B", doubles)
		}
		if ran := sqlCount(t, db, `SELECT COUNT(DISTINCT workflow_id) FROM workflow_actions WHERE type = 'EXECUTING'`); ran != n {
			t.Errorf("%d distinct workflows executed, want %d", ran, n)
		}

		// The three handed-back rows carry a second SCHEDULED claim (B), while the two A finished
		// rows carry exactly one; either way every row ends FINISHED and the per-run ledger is clean.
		if scheduledTwice := sqlCount(t, db, `SELECT COUNT(*) FROM (SELECT workflow_id FROM workflow_actions WHERE type = 'SCHEDULED' GROUP BY workflow_id HAVING COUNT(*) > 2)`); scheduledTwice != 0 {
			t.Errorf("%d workflows were scheduled more than twice", scheduledTwice)
		}
	})
}

// TestRepairAndClaimMutualExclusionSQLite mixes a fast stuck-workflow repair loop (the same
// startWorkflowRepairService sequence the engine runs) with two polling nodes over a local SQLite
// database. Half the rows are normal due work and half are stuck on a dead executor with an old
// modified timestamp. Every row must finish, each stuck row must be repaired exactly once, and no
// workflow may be started twice by repair and claim advancing together.
func TestRepairAndClaimMutualExclusionSQLite(t *testing.T) {
	RunTestWithSetup(t, func(t *testing.T, port int) {
		db := openClaimDB(t)
		repo := repository.NewWorkflowRepository(db, core.NewRealClock())

		t.Setenv(config.ENGINE_EXECUTOR_SIZE, "2")
		t.Setenv(config.ENGINE_BATCH_SIZE, "20")
		t.Setenv(config.ENGINE_LOW_PRIORITY_MAX_PERCENT, "50")
		t.Setenv(config.ENGINE_SHUTDOWN_TIMEOUT, "10s")
		t.Setenv(config.ENGINE_STUCK_WORKFLOWS_INTERVAL, "50ms")
		// The stuck rows are 10 minutes old, so the default 5-minute repair window selects them;
		// freshly claimed/running rows are seconds old and stay excluded by the age and active-executor
		// filters, exactly as in production where repair only recovers dead nodes' work.
		t.Setenv(config.ENGINE_STUCK_WORKFLOWS_REPAIR_AFTER_MINUTES, "5")
		t.Setenv(config.ENGINE_ORPHAN_WORKFLOWS_INTERVAL, "1h")

		now := time.Now().UTC()
		const normalN, stuckN = 12, 12
		var stuckIDs []int64
		for i := 0; i < normalN; i++ {
			insertDispatchRow(t, repo, fmt.Sprintf("race-normal-%d", i), "NEW", sql.NullString{},
				now.Add(-time.Minute), now.Add(-time.Minute))
		}
		for i := 0; i < stuckN; i++ {
			id := insertDispatchRow(t, repo, fmt.Sprintf("race-stuck-%d", i), "SCHEDULED",
				sql.NullString{String: "999", Valid: true}, now.Add(-10*time.Minute), now.Add(-10*time.Minute))
			stuckIDs = append(stuckIDs, id)
		}

		registry := map[string]func() core.Workflow{
			"InstantWorkflow": func() core.Workflow { return &common.InstantWorkflow{} },
		}
		ctxA, cancelA := context.WithCancel(context.Background())
		ctxB, cancelB := context.WithCancel(context.Background())
		wmA := common.StartBareEngine(ctxA, db, registry)
		wmB := common.StartBareEngine(ctxB, db, registry)
		defer func() {
			cancelA()
			cancelB()
			for name, wm := range map[string]*engine.WorkflowManager{"A": wmA, "B": wmB} {
				select {
				case <-wm.Done():
				case <-time.After(20 * time.Second):
					t.Errorf("node %s did not stop within 20s", name)
				}
			}
		}()

		waitSQLCount(t, db, `SELECT COUNT(*) FROM workflow WHERE workflow_type = 'InstantWorkflow' AND status = 'FINISHED'`,
			normalN+stuckN, 180*time.Second)

		if finished := sqlCount(t, db, `SELECT COUNT(*) FROM workflow WHERE workflow_type = 'InstantWorkflow' AND status = 'FINISHED'`); finished != normalN+stuckN {
			t.Errorf("finished rows = %d, want %d", finished, normalN+stuckN)
		}
		if doubles := sqlCount(t, db, `SELECT COUNT(*) FROM (SELECT workflow_id FROM workflow_actions WHERE type = 'EXECUTING' GROUP BY workflow_id HAVING COUNT(*) > 1)`); doubles != 0 {
			t.Errorf("%d workflows were executed more than once by repair/claim competition", doubles)
		}
		if ran := sqlCount(t, db, `SELECT COUNT(DISTINCT workflow_id) FROM workflow_actions WHERE type = 'EXECUTING'`); ran != normalN+stuckN {
			t.Errorf("%d distinct workflows executed, want %d", ran, normalN+stuckN)
		}
		for _, id := range stuckIDs {
			if repairs := sqlCount(t, db, `SELECT COUNT(*) FROM workflow_actions WHERE workflow_id = ? AND type = 'REPAIRED'`, id); repairs != 1 {
				t.Errorf("stuck workflow %d was repaired %d times, want exactly 1", id, repairs)
			}
		}
		if bad := sqlCount(t, db, `SELECT COUNT(*) FROM workflow WHERE status = 'LOCK' OR executor_id = '999'`); bad != 0 {
			t.Errorf("%d rows remain in LOCK or held by the dead executor 999", bad)
		}
	})
}
