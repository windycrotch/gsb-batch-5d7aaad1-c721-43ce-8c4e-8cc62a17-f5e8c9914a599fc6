package repository

import (
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/domain"
	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/models"
)

// TestReleaseAfterTakeoverDoesNotCorrupt exercises the shutdown release sequence against the real
// migrated SQLite schema: a holder's release is guarded by executor id AND modified timestamp, is
// idempotent, and a stale release from the previous holder cannot touch a row another node claimed.
func TestReleaseAfterTakeoverDoesNotCorrupt(t *testing.T) {
	repo, clock := newWorkflowRepo(t)
	base := clock.Now()
	wf := &domain.Workflow{
		Status:         "NEW",
		Created:        base,
		Modified:       base,
		NextActivation: sql.NullTime{Time: base.Add(-time.Hour), Valid: true},
		ExecutorGroup:  "default",
		WorkflowType:   "TakeoverType",
		ExternalID:     "release-takeover",
		BusinessKey:    "bk",
		State:          "Init",
		Priority:       models.PriorityNormal,
	}
	id, err := repo.Save(wf)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Node A claims the row through the same atomic claim path the engine uses.
	got, err := repo.ClaimPendingWorkflows(11, "default", []string{"TakeoverType"}, models.PriorityNormal, 10, nil)
	if err != nil {
		t.Fatalf("ClaimPendingWorkflows A: %v", err)
	}
	if len(*got) != 1 || (*got)[0].ID != id {
		t.Fatalf("A claim = %v, want exactly id %d", got, id)
	}
	aClaim := (*got)[0]
	if aClaim.ExecutorID.String != "11" || aClaim.Status != "SCHEDULED" {
		t.Fatalf("A claimed row = %+v; want SCHEDULED held by 11", aClaim)
	}

	// A shuts down and releases with the modified value its claim read.
	clock.Advance(time.Minute)
	if !repo.ReleaseHeldWorkflow(id, 11, aClaim.Modified) {
		t.Fatal("A's guarded release of its own held row failed")
	}
	released, err := repo.FindByID(id)
	if err != nil {
		t.Fatalf("FindByID after release: %v", err)
	}
	if released.Status != "IN_PROGRESS" || released.ExecutorID.Valid {
		t.Fatalf("after A release: status=%s executor=%v; want IN_PROGRESS with no executor", released.Status, released.ExecutorID)
	}

	// Repeating the exact same release must not report success or change the row.
	if repo.ReleaseHeldWorkflow(id, 11, aClaim.Modified) {
		t.Error("duplicate release reported success")
	}

	// Node B claims the handed-back row. Advancing the clock makes the claim's write a new modified.
	clock.Advance(time.Minute)
	gotB, err := repo.ClaimPendingWorkflows(22, "default", []string{"TakeoverType"}, models.PriorityNormal, 10, nil)
	if err != nil {
		t.Fatalf("ClaimPendingWorkflows B: %v", err)
	}
	if len(*gotB) != 1 || (*gotB)[0].ID != id {
		t.Fatalf("B claim = %v, want exactly id %d", gotB, id)
	}

	// A's stale releases (old executor + old modified, then old executor + the release-era modified)
	// must both be rejected and leave B's hold untouched.
	if repo.ReleaseHeldWorkflow(id, 11, aClaim.Modified) {
		t.Error("stale release with A's claim modified succeeded after B took over")
	}
	if repo.ReleaseHeldWorkflow(id, 11, released.Modified) {
		t.Error("release with former executor A and the release modified succeeded after B took over")
	}
	heldByB, err := repo.FindByID(id)
	if err != nil {
		t.Fatalf("FindByID after stale releases: %v", err)
	}
	if heldByB.Status != "SCHEDULED" || heldByB.ExecutorID.String != "22" {
		t.Fatalf("B's hold was corrupted by a stale release: status=%s executor=%v", heldByB.Status, heldByB.ExecutorID)
	}

	// B's own shutdown release reads the current row via FindHeldByExecutor, exactly as drain does.
	held, err := repo.FindHeldByExecutor(22, clock.Now().Add(time.Minute), 10)
	if err != nil {
		t.Fatalf("FindHeldByExecutor B: %v", err)
	}
	var current *domain.Workflow
	for i := range *held {
		if (*held)[i].ID == id {
			current = &(*held)[i]
		}
	}
	if current == nil {
		t.Fatal("B's held row was not returned by FindHeldByExecutor")
	}
	if !repo.ReleaseHeldWorkflow(id, 22, current.Modified) {
		t.Error("B's release with the freshly read modified failed")
	}
	if repo.ReleaseHeldWorkflow(id, 22, current.Modified) {
		t.Error("B's duplicate release reported success")
	}
	final, err := repo.FindByID(id)
	if err != nil {
		t.Fatalf("FindByID final: %v", err)
	}
	if final.ExecutorID.Valid || final.Status != "IN_PROGRESS" {
		t.Errorf("final row after B release: status=%s executor=%v; want IN_PROGRESS with no executor", final.Status, final.ExecutorID)
	}
}

// TestClaimAndRepairLockSerializeOnSQLite hammers the two paths that return a stuck row to the
// claimable pool — the repair service's conditional LockWorkflowByModified sequence and normal
// ClaimPendingWorkflows — concurrently against one SQLite database. The conditional writes are the
// mutual-exclusion boundary: after the storm every row is coherent (claimed by one node or repaired
// and waiting), none is left in LOCK, and none still points at the dead executor.
func TestClaimAndRepairLockSerializeOnSQLite(t *testing.T) {
	repo, clock := newWorkflowRepo(t)
	const n = 24
	ids := make([]int64, n)
	idSet := make(map[int64]bool, n)
	stuckModified := clock.Now().Add(-10 * time.Minute)
	for i := 0; i < n; i++ {
		wf := &domain.Workflow{
			Status:         "SCHEDULED",
			Created:        stuckModified,
			Modified:       stuckModified,
			NextActivation: sql.NullTime{Time: stuckModified, Valid: true},
			ExecutorID:     sql.NullString{String: "999", Valid: true},
			ExecutorGroup:  "default",
			WorkflowType:   "ContendType",
			ExternalID:     fmt.Sprintf("contend-%d", i),
			BusinessKey:    "bk",
			State:          "Init",
			Priority:       models.PriorityNormal,
		}
		id, err := repo.Save(wf)
		if err != nil {
			t.Fatalf("save contend row %d: %v", i, err)
		}
		ids[i] = id
		idSet[id] = true
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// One repairer runs the same lock -> reschedule -> clear sequence as startWorkflowRepairService.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			stuck, err := repo.FindStuckWorkflows("0", "default", 100)
			if err != nil || stuck == nil {
				continue
			}
			for _, wf := range *stuck {
				if !idSet[wf.ID] {
					continue
				}
				if repo.LockWorkflowByModified(wf.ID, wf.Modified) {
					// Make the row due strictly before the frozen test clock's now.
					_ = repo.UpdateNextActivationSpecific(wf.ID, clock.Now().Add(-time.Second))
					_ = repo.ClearExecutorId(wf.ID)
				}
			}
		}
	}()

	// Three polling nodes claim whatever the repairer has released.
	for _, execID := range []int64{1, 2, 3} {
		wg.Add(1)
		go func(execID int64) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := repo.ClaimPendingWorkflows(execID, "default", []string{"ContendType"},
					models.PriorityNormal, 50, nil); err != nil {
					// SQLite busy is retried by the busy timeout; a real error just ends this round.
					continue
				}
			}
		}(execID)
	}

	time.Sleep(2 * time.Second)
	close(stop)
	wg.Wait()

	for _, id := range ids {
		wf, err := repo.FindByID(id)
		if err != nil {
			t.Fatalf("FindByID %d after storm: %v", id, err)
		}
		if wf.Status == "LOCK" {
			t.Errorf("row %d was left in LOCK by an interrupted repair", id)
		}
		if wf.ExecutorID.String == "999" {
			t.Errorf("row %d still held by the dead executor 999", id)
		}
		switch wf.Status {
		case "SCHEDULED":
			if !wf.ExecutorID.Valid || wf.ExecutorID.String == "" {
				t.Errorf("claimed row %d has no executor", id)
			}
		case "IN_PROGRESS", "NEW":
			if wf.ExecutorID.Valid {
				t.Errorf("repaired-but-unclaimed row %d has executor %v", id, wf.ExecutorID)
			}
		default:
			t.Errorf("row %d ended in unexpected status %q", id, wf.Status)
		}
	}

	var total int
	if err := repo.db.QueryRow(`SELECT COUNT(*) FROM workflow WHERE workflow_type = 'ContendType'`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != n {
		t.Errorf("contend rows = %d, want %d (none may be lost)", total, n)
	}
}
