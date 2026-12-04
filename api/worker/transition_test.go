package worker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/alfg/openencoder/api/data"
	"github.com/alfg/openencoder/api/encoder"
	"github.com/alfg/openencoder/api/jobflow"
	"github.com/alfg/openencoder/api/testsupport"
	"github.com/alfg/openencoder/api/types"
	"github.com/gocraft/work"
	"github.com/gomodule/redigo/redis"
)

// fakeEncoder is a deterministic EncoderRunner: it reports fixed counters,
// blocks Run until cancelled or released, and records Cancel calls.
type fakeEncoder struct {
	mu          sync.Mutex
	started     chan struct{}
	canceled    chan struct{}
	release     chan struct{}
	runReturn   error
	frame       int
	fps         float64
	speed       string
	cancelCount int
	startOnce   sync.Once
	cancelOnce  sync.Once
}

func newFakeEncoder(frame int, fps float64, speed string) *fakeEncoder {
	return &fakeEncoder{
		started:  make(chan struct{}),
		canceled: make(chan struct{}),
		release:  make(chan struct{}),
		frame:    frame,
		fps:      fps,
		speed:    speed,
	}
}

func (f *fakeEncoder) Run(input, output, options string) error {
	f.startOnce.Do(func() { close(f.started) })
	select {
	case <-f.canceled:
		return encoder.ErrCancelled
	case <-f.release:
		return f.runReturn
	}
}

func (f *fakeEncoder) Cancel() {
	f.mu.Lock()
	f.cancelCount++
	f.mu.Unlock()
	f.cancelOnce.Do(func() { close(f.canceled) })
}

func (f *fakeEncoder) ProgressSnapshot() (int, float64, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.frame, f.fps, f.speed
}

func (f *fakeEncoder) CancelCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cancelCount
}

// releaseRun unblocks Run with the given return error.
func (f *fakeEncoder) releaseRun(err error) {
	f.runReturn = err
	select {
	case <-f.release:
	default:
		close(f.release)
	}
}

type spyQueue struct {
	mu    sync.Mutex
	calls []map[string]interface{}
}

func (q *spyQueue) Enqueue(jobName string, args map[string]interface{}) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	cp := map[string]interface{}{}
	for k, v := range args {
		cp[k] = v
	}
	q.calls = append(q.calls, cp)
	return nil
}

func (q *spyQueue) snapshot() []map[string]interface{} {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]map[string]interface{}, len(q.calls))
	copy(out, q.calls)
	return out
}

func waitFor(t *testing.T, timeout time.Duration, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// installHarness provisions Postgres + Redis (miniredis by default),
// installs a fresh registry and a fast progress interval, and restores all
// seam vars on cleanup.
func installHarness(t *testing.T) (*testsupport.DBEnv, *testsupport.RedisEnv, *jobflow.Registry) {
	t.Helper()
	env := testsupport.NewDBEnv(t, "worker")
	red := testsupport.NewRedisEnv(t)
	reg := jobflow.NewRegistry()

	savedRegistry := workerRegistry
	savedInterval := progressTickInterval
	savedGenPresigned := stageGeneratePresignedURL
	savedDownload := stageDownload
	savedProbe := stageProbe
	savedEncode := stageEncode
	savedUpload := stageUpload
	savedCleanup := stageCleanup
	savedCompleted := stageCompleted
	savedAlert := stageSendAlert
	savedNewEncoder := newEncoder

	workerRegistry = reg
	progressTickInterval = 15 * time.Millisecond

	t.Cleanup(func() {
		workerRegistry = savedRegistry
		progressTickInterval = savedInterval
		stageGeneratePresignedURL = savedGenPresigned
		stageDownload = savedDownload
		stageProbe = savedProbe
		stageEncode = savedEncode
		stageUpload = savedUpload
		stageCleanup = savedCleanup
		stageCompleted = savedCompleted
		stageSendAlert = savedAlert
		newEncoder = savedNewEncoder
	})
	return env, red, reg
}

// installFastStageFakes replaces every pipeline stage except the real encode
// stage (whose encoder factory is swapped per test). The fakes still drive
// the shared fenced status transitions.
func installFastStageFakes(probeFrames string) {
	stageGeneratePresignedURL = func(exec *jobflow.Execution, j types.Job) (string, error) {
		if err := exec.Transition(types.JobDownloading); err != nil {
			return "", err
		}
		return "https://presigned/input.mp4", nil
	}
	stageDownload = func(exec *jobflow.Execution, j types.Job, driver string) error {
		return exec.Transition(types.JobDownloading)
	}
	stageProbe = func(exec *jobflow.Execution, j types.Job) (*encoder.FFProbeResponse, error) {
		if err := exec.Transition(types.JobProbing); err != nil {
			return nil, err
		}
		return &encoder.FFProbeResponse{Streams: []encoder.Stream{{NbFrames: probeFrames}}}, nil
	}
	stageUpload = func(exec *jobflow.Execution, j types.Job) error {
		return exec.Transition(types.JobUploading)
	}
	stageCleanup = func(j types.Job) error { return nil }
	stageCompleted = func(j types.Job) error { return nil }
	stageSendAlert = func(j types.Job) error { return nil }
}

func workMessage(guid string, generation int64) *work.Job {
	return &work.Job{
		Name: "encode",
		Args: work.Q{
			"guid":        guid,
			"preset":      "test_preset",
			"source":      "input.mp4",
			"destination": "out/",
			"generation":  generation,
		},
	}
}

func runSendJobAsync(msg *work.Job) <-chan error {
	ch := make(chan error, 1)
	go func() {
		ch <- (&Context{}).SendJob(msg)
	}()
	return ch
}

func waitSendJob(t *testing.T, ch <-chan error) {
	t.Helper()
	select {
	case err := <-ch:
		if err != nil {
			t.Fatalf("SendJob returned error: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("SendJob did not return within timeout")
	}
}

func newTestService(reg *jobflow.Registry, q jobflow.Queue) *jobflow.Service {
	svc := jobflow.NewService(data.New().Jobs, q, "encode", reg)
	svc.DrainTimeout = 3 * time.Second
	return svc
}

// The sqlx aliased JOIN must scan encode fields and generation correctly
// for the worker's snapshot-based writes.
func TestJobJoinScansEncodeFields(t *testing.T) {
	env, _, _ := installHarness(t)
	id, guid := testsupport.CreateJobRow(t, env.DB, types.JobEncoding, 1)
	job, err := data.New().Jobs.GetJobByGUID(guid)
	if err != nil {
		t.Fatal(err)
	}
	if job.ID != id {
		t.Fatalf("job id = %d want %d", job.ID, id)
	}
	if job.Generation != 1 {
		t.Fatalf("generation = %d want 1", job.Generation)
	}
	if job.EncodeID == 0 {
		t.Fatal("encode.id was not scanned into EncodeID")
	}
	if !job.Progress.Valid || job.Progress.Float64 != 42.5 {
		t.Fatalf("progress not scanned: %+v", job.Progress)
	}
	if !job.FPS.Valid || job.FPS.Float64 != 30 {
		t.Fatalf("fps not scanned: %+v", job.FPS)
	}
	if !job.Speed.Valid || job.Speed.String != "1.5x" {
		t.Fatalf("speed not scanned: %+v", job.Speed)
	}
}

// A7 worker side: the real SendJob entry applies the cancel rule before any
// pipeline stage for a job already cancelled.
func TestSendJob_CancelledQueuedJobRunsNothing(t *testing.T) {
	env, _, _ := installHarness(t)

	called := make(chan struct{}, 16)
	stageDownload = func(exec *jobflow.Execution, j types.Job, driver string) error {
		called <- struct{}{}
		return nil
	}
	stageEncode = func(exec *jobflow.Execution, j types.Job, p *encoder.FFProbeResponse) error {
		called <- struct{}{}
		return nil
	}
	stageProbe = func(exec *jobflow.Execution, j types.Job) (*encoder.FFProbeResponse, error) {
		called <- struct{}{}
		return nil, nil
	}

	id, guid := testsupport.CreateJobRow(t, env.DB, types.JobCancelled, 1)
	ch := runSendJobAsync(workMessage(guid, 1))
	waitSendJob(t, ch)

	select {
	case <-called:
		t.Fatal("pipeline stage ran for a cancelled job")
	default:
	}
	st := testsupport.GetJobState(t, env.DB, id)
	if st.Status != types.JobCancelled || st.Progress != 42.5 {
		t.Fatalf("cancelled row changed: %+v", st)
	}
}

// A stale generation message (old queue delivery after a restart) cannot
// start a pipeline for a job already on generation 2.
func TestSendJob_StaleGenerationMessageSkipped(t *testing.T) {
	env, _, _ := installHarness(t)

	ran := make(chan struct{}, 16)
	stageDownload = func(exec *jobflow.Execution, j types.Job, driver string) error {
		ran <- struct{}{}
		return nil
	}

	id, guid := testsupport.CreateJobRow(t, env.DB, types.JobQueued, 2)
	ch := runSendJobAsync(workMessage(guid, 1)) // stale gen-1 message
	waitSendJob(t, ch)

	select {
	case <-ran:
		t.Fatal("stale generation message started the pipeline")
	default:
	}
	st := testsupport.GetJobState(t, env.DB, id)
	if st.Status != types.JobQueued || st.Generation != 2 || st.Progress != 42.5 {
		t.Fatalf("stale delivery changed the row: %+v", st)
	}
}

// A1/A2 through the real worker entry + shared service: cancelling a running
// encode stops the encoder, lands the job in cancelled, and freezes progress.
func TestCancelRunningExecution_StopsWritesAndLandsCancelled(t *testing.T) {
	env, _, reg := installHarness(t)
	installFastStageFakes("100")

	oldFake := newFakeEncoder(10, 24, "2x")
	newEncoder = func() EncoderRunner { return oldFake }

	id, guid := testsupport.CreateJobRow(t, env.DB, types.JobQueued, 1)
	svc := newTestService(reg, &spyQueue{})
	msg := workMessage(guid, 1)

	ch := runSendJobAsync(msg)

	waitFor(t, 3*time.Second, "encoder started", func() bool {
		select {
		case <-oldFake.started:
			return true
		default:
			return false
		}
	})
	waitFor(t, 3*time.Second, "first fenced progress write", func() bool {
		st := testsupport.GetJobState(t, env.DB, id)
		return st.Progress == 10 && st.Speed.Valid && st.Speed.String == "2x" && st.FPS.Float64 == 24
	})

	// Cancel through the same jobflow service the HTTP handler uses.
	job, out, err := svc.Cancel(context.Background(), id)
	if err != nil {
		t.Fatalf("service cancel: %v", err)
	}
	if !out.Changed || job.Status != types.JobCancelled {
		t.Fatalf("cancel outcome=%+v job=%s", out, job.Status)
	}

	waitSendJob(t, ch)

	if oldFake.CancelCount() == 0 {
		t.Fatal("worker did not signal the encoder to stop")
	}
	if st := testsupport.GetJobState(t, env.DB, id); st.Status != types.JobCancelled {
		t.Fatalf("final status = %q, want cancelled", st.Status)
	}

	// No new progress writes after cancellation: the tracker has exited and
	// the fence rejects further updates.
	before := testsupport.GetJobState(t, env.DB, id).Progress
	time.Sleep(250 * time.Millisecond)
	after := testsupport.GetJobState(t, env.DB, id)
	if after.Progress != before {
		t.Fatalf("progress kept writing after cancel: before=%v after=%+v", before, after)
	}
	if reg.Get(guid) != nil {
		t.Fatal("execution was not unregistered after exit")
	}
}

// A4 core fencing scenario: cancel a running attempt, restart (gen bump +
// reset), start the new generation through the real SendJob; a late
// old-generation write is rejected and the new run completes with its own
// counters.
func TestRestartAfterCancel_FencesOldAndStartsNew(t *testing.T) {
	env, _, reg := installHarness(t)
	installFastStageFakes("100")

	oldFake := newFakeEncoder(10, 24, "2x")
	newEncoder = func() EncoderRunner { return oldFake }

	id, guid := testsupport.CreateJobRow(t, env.DB, types.JobQueued, 1)
	q := &spyQueue{}
	svc := newTestService(reg, q)

	oldCh := runSendJobAsync(workMessage(guid, 1))
	waitFor(t, 3*time.Second, "old encoder started", func() bool {
		select {
		case <-oldFake.started:
			return true
		default:
			return false
		}
	})
	waitFor(t, 3*time.Second, "old progress landed", func() bool {
		st := testsupport.GetJobState(t, env.DB, id)
		return st.Progress == 10
	})

	if _, _, err := svc.Cancel(context.Background(), id); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	waitSendJob(t, oldCh)
	if st := testsupport.GetJobState(t, env.DB, id); st.Status != types.JobCancelled {
		t.Fatalf("old run final status = %q", st.Status)
	}

	job, out, err := svc.Restart(context.Background(), id)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	if out.Generation != 2 || job.Status != types.JobRestarting {
		t.Fatalf("restart outcome=%+v job=%+v", out, job)
	}
	st := testsupport.GetJobState(t, env.DB, id)
	if st.Generation != 2 || st.Status != types.JobRestarting || st.Progress != 0 || st.Speed.Valid {
		t.Fatalf("reset state wrong: %+v", st)
	}
	qCalls := q.snapshot()
	if len(qCalls) != 1 {
		t.Fatalf("restart enqueued %d messages, want 1", len(qCalls))
	}
	if gen, _ := qCalls[0]["generation"].(int64); gen != 2 {
		t.Fatalf("queued generation = %#v", qCalls[0]["generation"])
	}

	// Start the NEW execution through the real worker entry.
	newFake := newFakeEncoder(50, 60, "3x")
	newEncoder = func() EncoderRunner { return newFake }
	newCh := runSendJobAsync(workMessage(guid, 2))

	waitFor(t, 3*time.Second, "new encoder started", func() bool {
		select {
		case <-newFake.started:
			return true
		default:
			return false
		}
	})
	waitFor(t, 3*time.Second, "new progress values landed", func() bool {
		st := testsupport.GetJobState(t, env.DB, id)
		return st.Progress == 50 && st.Speed.Valid && st.Speed.String == "3x" && st.FPS.Float64 == 60
	})

	// A late write from the OLD generation must be rejected even while the
	// new execution is live.
	repo := data.New().Jobs
	applied, err := repo.WriteEncodeProgressFenced(guid, 1, 777, "old-speed", 1)
	if err != nil || applied {
		t.Fatalf("old gen progress write applied=%v err=%v", applied, err)
	}
	applied, err = repo.TransitionJobStatusFenced(guid, 1, types.JobCompleted, types.LiveJobStatuses...)
	if err != nil || applied {
		t.Fatalf("old gen status write applied=%v err=%v", applied, err)
	}
	st = testsupport.GetJobState(t, env.DB, id)
	if st.Progress != 50 || st.Speed.String != "3x" {
		t.Fatalf("old write corrupted new values: %+v", st)
	}

	// Let the new encoder finish successfully; the pipeline completes.
	newFake.releaseRun(nil)
	waitSendJob(t, newCh)

	st = testsupport.GetJobState(t, env.DB, id)
	if st.Status != types.JobCompleted || st.Generation != 2 {
		t.Fatalf("new run final state = %+v", st)
	}
	if st.Progress != 50 || st.Speed.String != "3x" || st.FPS.Float64 != 60 {
		t.Fatalf("new counters not preserved: %+v", st)
	}
	if reg.Get(guid) != nil {
		t.Fatal("registry still holds an execution for guid")
	}
}

// A4 overlap ordering: restart is issued while the old execution is still
// winding down after cancel; the service drain waits for the old execution
// to fully stop before the restart transaction result is delivered (the
// generation fence already rejects its writes the instant the restart
// transaction commits).
func TestRestartOverlappingOldExecution_DrainsBeforeRestartReturns(t *testing.T) {
	env, _, reg := installHarness(t)
	installFastStageFakes("100")

	oldFake := newFakeEncoder(10, 24, "2x")
	newEncoder = func() EncoderRunner { return oldFake }

	id, guid := testsupport.CreateJobRow(t, env.DB, types.JobQueued, 1)
	svc := newTestService(reg, &spyQueue{})

	oldCh := runSendJobAsync(workMessage(guid, 1))
	waitFor(t, 3*time.Second, "old encoder started", func() bool {
		select {
		case <-oldFake.started:
			return true
		default:
			return false
		}
	})
	waitFor(t, 3*time.Second, "old progress landed", func() bool {
		st := testsupport.GetJobState(t, env.DB, id)
		return st.Progress == 10
	})

	if _, _, err := svc.Cancel(context.Background(), id); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	// Restart immediately, without waiting for the old SendJob to return.
	restartErr := make(chan error, 1)
	var out *jobflow.Outcome
	go func() {
		_, o, err := svc.Restart(context.Background(), id)
		out = o
		restartErr <- err
	}()

	select {
	case err := <-restartErr:
		if err != nil {
			t.Fatalf("overlapping restart: %v", err)
		}
		if out == nil || out.Generation != 2 {
			t.Fatalf("restart outcome = %+v", out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("restart did not return while draining old execution")
	}

	// The old execution must have exited by now (drain waited on Done).
	waitSendJob(t, oldCh)
	if oldFake.CancelCount() == 0 {
		t.Fatal("old encoder was never signalled to cancel")
	}

	st := testsupport.GetJobState(t, env.DB, id)
	if st.Status != types.JobRestarting || st.Generation != 2 || st.Progress != 0 {
		t.Fatalf("post-overlap restart state = %+v", st)
	}

	// The new generation runs to completion with fresh counters.
	newFake := newFakeEncoder(50, 60, "3x")
	newEncoder = func() EncoderRunner { return newFake }
	newCh := runSendJobAsync(workMessage(guid, 2))
	waitFor(t, 3*time.Second, "new encoder started", func() bool {
		select {
		case <-newFake.started:
			return true
		default:
			return false
		}
	})
	waitFor(t, 3*time.Second, "new progress landed", func() bool {
		st := testsupport.GetJobState(t, env.DB, id)
		return st.Progress == 50 && st.Speed.Valid && st.Speed.String == "3x"
	})
	newFake.releaseRun(nil)
	waitSendJob(t, newCh)

	st = testsupport.GetJobState(t, env.DB, id)
	if st.Status != types.JobCompleted || st.Generation != 2 {
		t.Fatalf("final state = %+v", st)
	}
}

// Defense in depth: the worker guard itself rejects writes from a generation
// that lost the fence even if the API-level rule was bypassed.
func TestWorkerGuardRejectsSupersededGeneration(t *testing.T) {
	env, _, reg := installHarness(t)
	repo := data.New().Jobs

	id, guid := testsupport.CreateJobRow(t, env.DB, types.JobEncoding, 1)
	exec, err := jobflow.StartExecution(repo, guid, 1, reg)
	if err != nil || exec == nil {
		t.Fatalf("expected execution, err=%v exec=%v", err, exec)
	}
	defer exec.Finish()

	// Real sequence: cancel (status -> cancelled), then restart (gen 1 -> 2).
	if _, changed, err := repo.CancelJobIfLive(id); err != nil || !changed {
		t.Fatalf("cancel live job changed=%v err=%v", changed, err)
	}
	if _, _, err := repo.BeginRestart(id); err != nil {
		t.Fatal(err)
	}
	// The guard still holds generation 1; every write must be rejected.
	if err := exec.Transition(types.JobUploading); !errors.Is(err, jobflow.ErrExecutionSuperseded) {
		t.Fatalf("expected ErrExecutionSuperseded, got %v", err)
	}
	applied, err := exec.WriteProgress(1, "x", 1)
	if err != nil || applied {
		t.Fatalf("stale exec progress applied=%v err=%v", applied, err)
	}
	alive, err := exec.Alive()
	if err != nil || alive {
		t.Fatalf("old gen alive=%v err=%v want false", alive, err)
	}
}

// A8: the real gocraft/work pool over a Redis protocol endpoint delivers a
// message to the real (*Context).SendJob entry and the fenced pipeline
// reaches completion.
func TestRealWorkPoolDispatchesToSendJob(t *testing.T) {
	env, red, _ := installHarness(t)

	encodeEntered := make(chan struct{}, 1)
	releaseEncode := make(chan struct{})
	completedSignaled := make(chan struct{}, 1)

	stageDownload = func(exec *jobflow.Execution, j types.Job, driver string) error {
		return exec.Transition(types.JobDownloading)
	}
	stageProbe = func(exec *jobflow.Execution, j types.Job) (*encoder.FFProbeResponse, error) {
		if err := exec.Transition(types.JobProbing); err != nil {
			return nil, err
		}
		return &encoder.FFProbeResponse{Streams: []encoder.Stream{{NbFrames: "100"}}}, nil
	}
	stageEncode = func(exec *jobflow.Execution, j types.Job, p *encoder.FFProbeResponse) error {
		if err := exec.Transition(types.JobEncoding); err != nil {
			return err
		}
		select {
		case encodeEntered <- struct{}{}:
		default:
		}
		<-releaseEncode
		return nil
	}
	stageUpload = func(exec *jobflow.Execution, j types.Job) error {
		return exec.Transition(types.JobUploading)
	}
	stageCleanup = func(j types.Job) error { return nil }
	stageCompleted = func(j types.Job) error {
		select {
		case completedSignaled <- struct{}{}:
		default:
		}
		return nil
	}
	stageSendAlert = func(j types.Job) error { return nil }

	id, guid := testsupport.CreateJobRow(t, env.DB, types.JobQueued, 1)
	ns := "oe_worker_pool_" + sanitizeWorkerName(t.Name())
	purgeWorkerQueue(t, red.Addr, ns+":jobs:encode")

	pool := work.NewWorkerPool(Context{}, 1, ns, red.NewPool())
	pool.Middleware((*Context).Log)
	pool.Middleware((*Context).FindJob)
	pool.Job("encode", (*Context).SendJob)
	pool.Start()
	t.Cleanup(pool.Stop)

	enqueuer := red.NewEnqueuer(ns)
	if _, err := enqueuer.Enqueue("encode", work.Q{
		"guid": guid, "preset": "test_preset", "source": "input.mp4",
		"destination": "out/", "generation": int64(1),
	}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	waitFor(t, 5*time.Second, "pool dispatch to SendJob", func() bool {
		select {
		case <-encodeEntered:
			return true
		default:
			return false
		}
	})

	close(releaseEncode)
	waitFor(t, 5*time.Second, "pipeline completed signal", func() bool {
		select {
		case <-completedSignaled:
			return true
		default:
			return false
		}
	})

	st := testsupport.GetJobState(t, env.DB, id)
	if st.Status != types.JobCompleted {
		t.Fatalf("pool-driven job status = %q, want completed", st.Status)
	}
}

// A7 end-to-end queue ordering: the message is sitting in the real Redis
// queue when the cancel lands; once the pool starts, the real worker entry
// consumes it and skips execution because the row is cancelled.
func TestCancelQueuedMessageBeforePoolPicksItUp(t *testing.T) {
	env, red, reg := installHarness(t)

	ran := make(chan struct{}, 16)
	stageDownload = func(exec *jobflow.Execution, j types.Job, driver string) error {
		ran <- struct{}{}
		return exec.Transition(types.JobDownloading)
	}
	stageEncode = func(exec *jobflow.Execution, j types.Job, p *encoder.FFProbeResponse) error {
		ran <- struct{}{}
		return exec.Transition(types.JobEncoding)
	}
	stageProbe = func(exec *jobflow.Execution, j types.Job) (*encoder.FFProbeResponse, error) {
		ran <- struct{}{}
		return &encoder.FFProbeResponse{}, nil
	}

	id, guid := testsupport.CreateJobRow(t, env.DB, types.JobQueued, 1)
	ns := "oe_worker_cancelq_" + sanitizeWorkerName(t.Name())
	key := ns + ":jobs:encode"
	purgeWorkerQueue(t, red.Addr, key)

	pool := work.NewWorkerPool(Context{}, 1, ns, red.NewPool())
	pool.Middleware((*Context).Log)
	pool.Middleware((*Context).FindJob)
	pool.Job("encode", (*Context).SendJob)

	// Enqueue while no pool is consuming.
	enqueuer := red.NewEnqueuer(ns)
	if _, err := enqueuer.Enqueue("encode", work.Q{
		"guid": guid, "preset": "test_preset", "source": "input.mp4",
		"destination": "out/", "generation": int64(1),
	}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	// Cancel through the shared service before the worker picks the message.
	svc := newTestService(reg, &spyQueue{})
	if _, _, err := svc.Cancel(context.Background(), id); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	// Now start the real pool; it must consume and skip.
	pool.Start()
	t.Cleanup(pool.Stop)

	conn, err := redis.Dial("tcp", red.Addr, redis.DialConnectTimeout(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	waitFor(t, 5*time.Second, "queued message consumed", func() bool {
		n, err := redis.Int(conn.Do("LLEN", key))
		return err == nil && n == 0
	})

	// Give the skip path a moment to complete (the consume wait already
	// means SendJob dequeued; the guard skip is synchronous).
	time.Sleep(200 * time.Millisecond)
	select {
	case <-ran:
		t.Fatal("worker ran a pipeline stage for a job cancelled while queued")
	default:
	}
	st := testsupport.GetJobState(t, env.DB, id)
	if st.Status != types.JobCancelled || st.Progress != 42.5 {
		t.Fatalf("cancelled-while-queued row changed: %+v", st)
	}
}

// purgeWorkerQueue removes a queue list key so a persistent real Redis
// cannot leak messages from earlier runs into a pool-driven test.
func purgeWorkerQueue(t *testing.T, addr, key string) {
	t.Helper()
	conn, err := redis.Dial("tcp", addr, redis.DialConnectTimeout(2*time.Second))
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = conn.Do("DEL", key)
}

func sanitizeWorkerName(name string) string {
	var b []byte
	for i := 0; i < len(name); i++ {
		r := rune(name[i])
		if r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b = append(b, byte(r))
		} else {
			b = append(b, '_')
		}
	}
	s := string(b)
	if len(s) > 50 {
		s = s[len(s)-50:]
	}
	return s
}
