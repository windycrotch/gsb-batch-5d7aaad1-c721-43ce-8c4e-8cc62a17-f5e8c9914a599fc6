package jobflow_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/alfg/openencoder/api/jobflow"
	"github.com/alfg/openencoder/api/types"
)

// ---- fakes ----

type fakeRepo struct {
	mu sync.Mutex

	jobs map[int64]*types.Job

	cancelCalls   []int64
	beginCalls    []int64
	rollbackCalls []string

	cancelGen     int64
	cancelChanged bool
	cancelErr     error

	beginPrev string
	beginGen  int64
	beginErr  error

	transitionApplied bool
	progressApplied   bool
	transferApplied   bool
	alive             bool

	transitionCalls []fencedCall
	progressCalls   []progressCall
}

type fencedCall struct {
	guid       string
	generation int64
	to         string
	from       []string
}

type progressCall struct {
	guid       string
	generation int64
	progress   float64
	speed      string
	fps        float64
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{
		jobs:              map[int64]*types.Job{},
		cancelGen:         1,
		cancelChanged:     true,
		beginPrev:         types.JobCancelled,
		beginGen:          2,
		transitionApplied: true,
		progressApplied:   true,
		transferApplied:   true,
		alive:             true,
	}
}

func (r *fakeRepo) GetJobByID(id int64) (*types.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.jobs[id]
	if !ok {
		return nil, nil
	}
	cp := *j
	return &cp, nil
}

func (r *fakeRepo) GetJobByGUID(guid string) (*types.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, j := range r.jobs {
		if j.GUID == guid {
			cp := *j
			return &cp, nil
		}
	}
	return nil, nil
}

func (r *fakeRepo) CancelJobIfLive(id int64) (int64, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancelCalls = append(r.cancelCalls, id)
	if r.cancelErr != nil {
		return 0, false, r.cancelErr
	}
	if r.cancelChanged {
		if j, ok := r.jobs[id]; ok {
			j.Status = types.JobCancelled
		}
	}
	return r.cancelGen, r.cancelChanged, nil
}

func (r *fakeRepo) BeginRestart(id int64) (string, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.beginCalls = append(r.beginCalls, id)
	if r.beginErr != nil {
		return "", 0, r.beginErr
	}
	if j, ok := r.jobs[id]; ok {
		j.Status = types.JobRestarting
		j.Generation = r.beginGen
	}
	return r.beginPrev, r.beginGen, nil
}

func (r *fakeRepo) RollbackRestartStatus(id int64, prevStatus string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rollbackCalls = append(r.rollbackCalls, prevStatus)
	if j, ok := r.jobs[id]; ok {
		j.Status = prevStatus
	}
	return nil
}

func (r *fakeRepo) TransitionJobStatusFenced(guid string, generation int64, to string, from ...string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.transitionCalls = append(r.transitionCalls, fencedCall{guid: guid, generation: generation, to: to, from: from})
	return r.transitionApplied, nil
}

func (r *fakeRepo) WriteEncodeProgressFenced(guid string, generation int64, progress float64, speed string, fps float64) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.progressCalls = append(r.progressCalls, progressCall{guid: guid, generation: generation, progress: progress, speed: speed, fps: fps})
	return r.progressApplied, nil
}

func (r *fakeRepo) WriteTransferProgressFenced(guid string, generation int64, progress float64) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.transferApplied, nil
}

func (r *fakeRepo) JobExecutionAlive(guid string, generation int64) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.alive, nil
}

type fakeQueue struct {
	mu    sync.Mutex
	calls []queuedMsg
	err   error
}

type queuedMsg struct {
	name string
	args map[string]interface{}
}

func (q *fakeQueue) Enqueue(name string, args map[string]interface{}) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.err != nil {
		return q.err
	}
	cp := map[string]interface{}{}
	for k, v := range args {
		cp[k] = v
	}
	q.calls = append(q.calls, queuedMsg{name: name, args: cp})
	return nil
}

func mustConflict(t *testing.T, err error, code jobflow.ErrorCode, httpStatus int) *jobflow.ConflictError {
	t.Helper()
	var ce *jobflow.ConflictError
	if !errors.As(err, &ce) {
		t.Fatalf("expected *ConflictError, got %T: %v", err, err)
	}
	if ce.Code != code || ce.HTTPStatus != httpStatus {
		t.Fatalf("conflict code=%s http=%d, want %s/%d (msg=%s)", ce.Code, ce.HTTPStatus, code, httpStatus, ce.Message)
	}
	return ce
}

// ---- rule tables ----

func TestDecideCancelRules(t *testing.T) {
	live := []string{
		types.JobQueued, types.JobRestarting, types.JobDownloading,
		types.JobProbing, types.JobEncoding, types.JobUploading,
	}
	for _, st := range live {
		d := jobflow.DecideCancel(st)
		if !d.Allowed || d.Outcome != jobflow.ResultCancelled || d.HTTPStatus != 200 {
			t.Fatalf("cancel(%q) = %+v, want allowed cancelled/200", st, d)
		}
		if !jobflow.CanCancel(st) {
			t.Fatalf("CanCancel(%q) = false", st)
		}
	}

	d := jobflow.DecideCancel(types.JobCancelled)
	if !d.Allowed || d.Outcome != jobflow.ResultAlreadyCancelled {
		t.Fatalf("cancel(cancelled) = %+v want idempotent", d)
	}

	mustDeny := map[string]jobflow.ErrorCode{
		types.JobCompleted: jobflow.CodeCompleted,
		types.JobError:     jobflow.CodeFailed,
		"bogus":            jobflow.CodeInvalidTransition,
	}
	for st, code := range mustDeny {
		d := jobflow.DecideCancel(st)
		if d.Allowed || d.Code != code || d.HTTPStatus != 409 {
			t.Fatalf("cancel(%q) = %+v want deny %s/409", st, d, code)
		}
	}
}

func TestDecideRestartRules(t *testing.T) {
	for _, st := range []string{types.JobCancelled, types.JobError} {
		d := jobflow.DecideRestart(st)
		if !d.Allowed || d.Outcome != jobflow.ResultRestarted {
			t.Fatalf("restart(%q) = %+v want allowed", st, d)
		}
		if !jobflow.CanRestart(st) {
			t.Fatalf("CanRestart(%q) = false", st)
		}
	}

	for _, st := range []string{
		types.JobQueued, types.JobRestarting, types.JobDownloading,
		types.JobProbing, types.JobEncoding, types.JobUploading,
	} {
		d := jobflow.DecideRestart(st)
		if d.Allowed || d.Code != jobflow.CodeAlreadyRunning || d.HTTPStatus != 409 {
			t.Fatalf("restart(%q) = %+v want JOB_ALREADY_RUNNING/409", st, d)
		}
	}

	d := jobflow.DecideRestart(types.JobCompleted)
	if d.Allowed || d.Code != jobflow.CodeCompleted {
		t.Fatalf("restart(completed) = %+v want JOB_COMPLETED", d)
	}
}

// ---- service orchestration ----

func TestServiceCancelLiveAndIdempotent(t *testing.T) {
	repo := newFakeRepo()
	repo.jobs[7] = &types.Job{ID: 7, GUID: "g7", Status: types.JobEncoding, Generation: 1}
	q := &fakeQueue{}
	svc := jobflow.NewService(repo, q, "encode", jobflow.NewRegistry())

	job, out, err := svc.Cancel(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Changed || out.Result != jobflow.ResultCancelled || out.Generation != 1 {
		t.Fatalf("cancel outcome = %+v", out)
	}
	if job.Status != types.JobCancelled {
		t.Fatalf("returned job status = %q", job.Status)
	}
	if len(repo.cancelCalls) != 1 || repo.cancelCalls[0] != 7 {
		t.Fatalf("CancelJobIfLive calls = %v", repo.cancelCalls)
	}

	// Repeat cancel: explicit idempotent success, no second conditional write.
	job2, out2, err := svc.Cancel(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if out2.Changed || out2.Result != jobflow.ResultAlreadyCancelled {
		t.Fatalf("repeat cancel outcome = %+v job=%s", out2, job2.Status)
	}
	if len(repo.cancelCalls) != 1 {
		t.Fatalf("idempotent cancel must not hit DB conditional update, calls=%v", repo.cancelCalls)
	}
}

func TestServiceCancelRejectsCompletedAndMissing(t *testing.T) {
	repo := newFakeRepo()
	repo.jobs[8] = &types.Job{ID: 8, GUID: "g8", Status: types.JobCompleted}
	svc := jobflow.NewService(repo, &fakeQueue{}, "encode", nil)

	_, _, err := svc.Cancel(context.Background(), 8)
	mustConflict(t, err, jobflow.CodeCompleted, 409)
	if len(repo.cancelCalls) != 0 {
		t.Fatal("completed job must not be conditionally cancelled")
	}

	_, _, err = svc.Cancel(context.Background(), 999)
	mustConflict(t, err, jobflow.CodeNotFound, 404)
}

func TestServiceRestartCommitsBumpThenEnqueuesGeneration(t *testing.T) {
	repo := newFakeRepo()
	repo.jobs[3] = &types.Job{ID: 3, GUID: "g3", Preset: "p", Source: "s", Destination: "d", Status: types.JobCancelled, Generation: 1}
	q := &fakeQueue{}
	reg := jobflow.NewRegistry()
	svc := jobflow.NewService(repo, q, "encode", reg)
	svc.DrainTimeout = 50 * time.Millisecond

	job, out, err := svc.Restart(context.Background(), 3)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Changed || out.Generation != 2 || out.Result != jobflow.ResultRestarted {
		t.Fatalf("restart outcome = %+v", out)
	}
	if job.Status != types.JobRestarting || job.Generation != 2 {
		t.Fatalf("returned job = status=%s gen=%d", job.Status, job.Generation)
	}
	if len(q.calls) != 1 || q.calls[0].name != "encode" {
		t.Fatalf("queue calls = %+v", q.calls)
	}
	args := q.calls[0].args
	if args["guid"] != "g3" || args["generation"] != int64(2) {
		t.Fatalf("queued args = %+v", args)
	}
	if len(repo.beginCalls) != 1 || len(repo.rollbackCalls) != 0 {
		t.Fatalf("begin=%v rollback=%v", repo.beginCalls, repo.rollbackCalls)
	}
}

func TestServiceRestartEnqueueFailureRollsBack(t *testing.T) {
	repo := newFakeRepo()
	repo.beginPrev = types.JobCancelled
	repo.jobs[4] = &types.Job{ID: 4, GUID: "g4", Status: types.JobCancelled, Generation: 1}
	q := &fakeQueue{err: errors.New("redis down")}
	svc := jobflow.NewService(repo, q, "encode", nil)

	_, _, err := svc.Restart(context.Background(), 4)
	var eq *jobflow.EnqueueError
	if !errors.As(err, &eq) {
		t.Fatalf("expected *EnqueueError, got %T: %v", err, err)
	}
	if len(repo.rollbackCalls) != 1 || repo.rollbackCalls[0] != types.JobCancelled {
		t.Fatalf("rollback calls = %v", repo.rollbackCalls)
	}
	j := repo.jobs[4]
	if j.Status != types.JobCancelled {
		t.Fatalf("status after failed restart = %q want cancelled", j.Status)
	}
}

func TestServiceRestartRejectsActiveWithoutTransaction(t *testing.T) {
	repo := newFakeRepo()
	repo.jobs[5] = &types.Job{ID: 5, GUID: "g5", Status: types.JobEncoding, Generation: 1}
	q := &fakeQueue{}
	svc := jobflow.NewService(repo, q, "encode", nil)

	_, _, err := svc.Restart(context.Background(), 5)
	mustConflict(t, err, jobflow.CodeAlreadyRunning, 409)
	if len(repo.beginCalls) != 0 || len(q.calls) != 0 {
		t.Fatalf("active restart must not begin transaction or enqueue: begin=%v q=%d", repo.beginCalls, len(q.calls))
	}
}

// ---- execution guard ----

func TestStartExecutionAdmission(t *testing.T) {
	repo := newFakeRepo()

	// Live matching generation -> execution.
	repo.jobs[1] = &types.Job{ID: 1, GUID: "live", Status: types.JobEncoding, Generation: 2}
	e, err := jobflow.StartExecution(repo, "live", 2, nil)
	if err != nil || e == nil || e.Generation() != 2 {
		t.Fatalf("live gen match: e=%v err=%v", e, err)
	}
	e.Finish()

	// Cancelled row -> skip.
	repo.jobs[2] = &types.Job{ID: 2, GUID: "canceled", Status: types.JobCancelled, Generation: 1}
	e, err = jobflow.StartExecution(repo, "canceled", 1, nil)
	if err != nil || e != nil {
		t.Fatalf("cancelled must be skipped: e=%v err=%v", e, err)
	}

	// Stale message generation -> skip.
	repo.jobs[3] = &types.Job{ID: 3, GUID: "stale", Status: types.JobQueued, Generation: 3}
	e, err = jobflow.StartExecution(repo, "stale", 1, nil)
	if err != nil || e != nil {
		t.Fatalf("stale gen must be skipped: e=%v err=%v", e, err)
	}

	// Missing job -> skip (nil, nil).
	e, err = jobflow.StartExecution(repo, "ghost", 1, nil)
	if err != nil || e != nil {
		t.Fatalf("missing job must be skipped: e=%v err=%v", e, err)
	}

	// Legacy message without generation defaults to attempt 1.
	repo.jobs[4] = &types.Job{ID: 4, GUID: "legacy", Status: types.JobQueued, Generation: 1}
	e, err = jobflow.StartExecution(repo, "legacy", 0, nil)
	if err != nil || e == nil {
		t.Fatalf("legacy gen=0 should map to 1: e=%v err=%v", e, err)
	}
	e.Finish()
}

func TestExecutionFencedWritesMapRejection(t *testing.T) {
	repo := newFakeRepo()
	repo.jobs[1] = &types.Job{ID: 1, GUID: "g", Status: types.JobEncoding, Generation: 1}
	e, err := jobflow.StartExecution(repo, "g", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Finish()

	if err := e.Transition(types.JobUploading); err != nil {
		t.Fatalf("fenced transition should apply: %v", err)
	}
	if len(repo.transitionCalls) != 1 || repo.transitionCalls[0].to != types.JobUploading {
		t.Fatalf("transition calls = %+v", repo.transitionCalls)
	}

	// Fence rejection -> ErrExecutionSuperseded.
	repo.transitionApplied = false
	if err := e.Transition(types.JobCompleted); !errors.Is(err, jobflow.ErrExecutionSuperseded) {
		t.Fatalf("rejected transition err = %v want ErrExecutionSuperseded", err)
	}
	if e.TryTransition(types.JobCompleted) {
		t.Fatal("TryTransition should return false on fence rejection")
	}

	repo.progressApplied = false
	applied, err := e.WriteProgress(50, "3x", 60)
	if err != nil || applied {
		t.Fatalf("stale progress write applied=%v err=%v", applied, err)
	}
	repo.transferApplied = false
	applied, err = e.WriteTransferProgress(100)
	if err != nil || applied {
		t.Fatalf("stale transfer write applied=%v err=%v", applied, err)
	}
}

func TestRegistryStopAndWait(t *testing.T) {
	reg := jobflow.NewRegistry()
	repo := newFakeRepo()
	repo.jobs[1] = &types.Job{ID: 1, GUID: "g", Status: types.JobEncoding, Generation: 1}
	e, err := jobflow.StartExecution(repo, "g", 1, reg)
	if err != nil {
		t.Fatal(err)
	}
	if reg.Get("g") != e {
		t.Fatal("execution not registered")
	}

	// WaitStopped with no signal times out (returns false).
	if reg.WaitStopped("g", 1, 20*time.Millisecond) {
		t.Fatal("WaitStopped should time out while execution runs")
	}

	reg.RequestCancel("g")
	select {
	case <-e.StopChan():
	case <-time.After(time.Second):
		t.Fatal("RequestCancel did not close stop channel")
	}

	e.Finish()
	select {
	case <-e.Done():
	case <-time.After(time.Second):
		t.Fatal("Finish did not close done channel")
	}
	if !reg.WaitStopped("g", 1, time.Second) {
		t.Fatal("WaitStopped should return true after Finish")
	}
	if reg.Get("g") != nil {
		t.Fatal("execution should be unregistered after Finish")
	}
}
