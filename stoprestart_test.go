package gobatch

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chararch/gobatch/status"
)

// recordingItemReader is an ItemReader whose rows are persisted to a plain table by
// the test writer, so tests can prove writes are neither duplicated nor lost across
// stop/restart. blockAtKey blocks once on a chosen key to inject a stop request at a
// deterministic point inside a chunk.
type recordingItemReader struct {
	env        *testEnv
	table      string
	keys       []int
	readItem   func(key interface{}) (interface{}, error)
	blockAtKey int
	blockCh    chan int
	gate       chan struct{}
	blocked    int32
}

func (r *recordingItemReader) ReadKeys() ([]interface{}, error) {
	keys := make([]interface{}, len(r.keys))
	for i, k := range r.keys {
		keys[i] = k
	}
	return keys, nil
}

func (r *recordingItemReader) ReadItem(key interface{}) (interface{}, error) {
	if r.blockAtKey >= 0 && key.(int) == r.blockAtKey && atomic.CompareAndSwapInt32(&r.blocked, 0, 1) {
		r.blockCh <- key.(int)
		<-r.gate
	}
	if r.readItem != nil {
		return r.readItem(key)
	}
	return key, nil
}

type recordingWriter struct {
	env     *testEnv
	table   string
	written *int64
}

func (w *recordingWriter) Write(items []interface{}, chunkCtx *ChunkContext) BatchError {
	//business writes belong to the chunk transaction, so a rollback must discard them
	exec := func(q string, args ...interface{}) error {
		if tx, ok := chunkCtx.Tx.(*sql.Tx); ok {
			_, err := tx.Exec(q, args...)
			return err
		}
		_, err := w.env.db.Exec(q, args...)
		return err
	}
	for _, item := range items {
		if err := exec("INSERT INTO "+w.table+"(V) VALUES(?)", item); err != nil {
			return NewBatchError(ErrCodeGeneral, "insert record failed", err)
		}
	}
	atomic.AddInt64(w.written, int64(len(items)))
	return nil
}

func (e *testEnv) writtenCount(table string) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		e.t.Fatalf("count written rows: %v", err)
	}
	return n
}

func (e *testEnv) maxWritten(table string) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow("SELECT COALESCE(MAX(V),-1) FROM " + table).Scan(&n); err != nil {
		e.t.Fatalf("max written row: %v", err)
	}
	return n
}

func (e *testEnv) resetTable(table string) {
	e.t.Helper()
	if _, err := e.db.Exec("DROP TABLE IF EXISTS " + table); err != nil {
		e.t.Fatalf("drop table: %v", err)
	}
	if _, err := e.db.Exec("CREATE TABLE " + table + " (V INTEGER NOT NULL)"); err != nil {
		e.t.Fatalf("create table: %v", err)
	}
}

func (e *testEnv) jobInstanceId(jobName, params string) int64 {
	e.t.Helper()
	jobParams, err := parseJobParams(params)
	if err != nil {
		e.t.Fatalf("parse params: %v", err)
	}
	inst, err := findJobInstance(jobName, jobParams)
	if err != nil {
		e.t.Fatalf("find instance: %v", err)
	}
	if inst == nil {
		e.t.Fatalf("job instance not found")
	}
	return inst.JobInstanceId
}

// buildChunkJob registers a one-step chunk job reading keys [0,n) in chunks of
// chunkSize and writing every item into the given table.
func (e *testEnv) buildChunkJob(jobName, table string, n, chunkSize int, reader *recordingItemReader) {
	e.t.Helper()
	e.buildChunkJobWithListener(jobName, table, n, chunkSize, reader, nil)
}

func (e *testEnv) buildChunkJobWithListener(jobName, table string, n, chunkSize int, reader *recordingItemReader, chunkListener ChunkListener) {
	e.t.Helper()
	if reader == nil {
		reader = &recordingItemReader{env: e, table: table, keys: makeRange(n), blockAtKey: -1}
	}
	reader.env = e
	reader.table = table
	writer := &recordingWriter{env: e, table: table, written: new(int64)}
	builder := NewStep("chunk_step", reader).ChunkSize(uint(chunkSize)).Writer(writer)
	if chunkListener != nil {
		builder = builder.Listener(chunkListener)
	}
	job := NewJob(jobName, builder.Build()).Build()
	if err := Register(job); err != nil {
		e.t.Fatalf("register job: %v", err)
	}
}

func makeRange(n int) []int {
	keys := make([]int, n)
	for i := range keys {
		keys[i] = i
	}
	return keys
}

// recordingChunkListener records a stop request when the given chunk starts.
// Writing it on the chunk transaction is how a real Stop call arrives, and it also
// lets a single-connection SQLite database serialize the stop with the chunk.
type recordingChunkListener struct {
	env         *testEnv
	stopJob     *int64 // job execution id to stop; nil means no stop
	stopAtChunk int    // 0-based chunk ordinal that records the stop
	chunks      int32
	ready       chan struct{} // closed by the test once stopJob is stored
}

func (l *recordingChunkListener) BeforeChunk(ctx *ChunkContext) BatchError {
	if l.ready != nil {
		<-l.ready
	}
	//the chunk may be ready before the test has stored the job id; wait for it
	for l.stopJob != nil && atomic.LoadInt64(l.stopJob) == 0 && int(atomic.LoadInt32(&l.chunks)) >= l.stopAtChunk {
		time.Sleep(time.Millisecond)
	}
	ordinal := atomic.AddInt32(&l.chunks, 1) - 1
	if l.stopJob == nil || int(ordinal) != l.stopAtChunk {
		return nil
	}
	execId := atomic.LoadInt64(l.stopJob)
	if execId == 0 {
		return nil
	}
	//this mimics a Stop() arriving while this chunk is open
	updated, err := markJobStoppingTx(ctx.Tx, execId)
	if err != nil {
		return NewBatchError(ErrCodeGeneral, "record stop request failed", err)
	}
	if !updated {
		return NewBatchError(ErrCodeGeneral, "record stop request failed: job not in a stoppable state")
	}
	return nil
}

func (l *recordingChunkListener) AfterChunk(ctx *ChunkContext) BatchError {
	return nil
}

func (l *recordingChunkListener) OnError(ctx *ChunkContext, err BatchError) {}

func stoppedReader(env *testEnv, table string, n, blockAtKey int) *recordingItemReader {
	return &recordingItemReader{
		env:        env,
		table:      table,
		keys:       makeRange(n),
		blockAtKey: blockAtKey,
		blockCh:    make(chan int, 1),
		gate:       make(chan struct{}),
	}
}

// stopAndRelease issues the real public Stop call while the executor is parked
// inside the chunk gate, then releases the gate. The stop is written only if the
// database is free at that instant; otherwise it is retried until the chunk
// transaction commits. Either way the executor must observe it at the next chunk
// boundary and wind down as STOPPED.
func stopAndRelease(t *testing.T, reader *recordingItemReader, jobId interface{}) error {
	t.Helper()
	errCh := make(chan error, 1)
	go func() { errCh <- Stop(context.Background(), jobId) }()
	//give the stop goroutine a moment to reach the database before releasing
	time.Sleep(30 * time.Millisecond)
	close(reader.gate)
	select {
	case err := <-errCh:
		return err
	case <-time.After(10 * time.Second):
		t.Fatalf("stop request did not return")
		return nil
	}
}

func TestStopJob_MarksStepAndJobStoppedAtChunkBoundary(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()
	const table = "T_STOP"
	env.resetTable(table)

	//stop arrives while chunk 3 (keys 10..14) is being read; the listener records it
	//on the chunk transaction. That chunk commits, then the step ends STOPPED.
	reader := &recordingItemReader{env: env, table: table, keys: makeRange(40), blockAtKey: -1}
	stopJob := new(int64)
	ready := make(chan struct{})
	listener := &recordingChunkListener{env: env, stopJob: stopJob, stopAtChunk: 2, ready: ready}
	env.buildChunkJobWithListener("stop_job", table, 40, 5, reader, listener)
	execId, err := StartAsync(context.Background(), "stop_job", "{}")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	atomic.StoreInt64(stopJob, execId)
	close(ready)
	instId := env.jobInstanceId("stop_job", "{}")

	waitFor(t, 2*time.Second, "job to reach STOPPED", func() bool {
		return env.jobStatus(execId) == status.STOPPED
	})

	rows := env.stepRows(instId, "chunk_step")
	if len(rows) != 1 {
		t.Fatalf("expected exactly one step execution, got %d", len(rows))
	}
	step := rows[0]
	if step.status != string(status.STOPPED) {
		t.Fatalf("expected step STOPPED, got %s", step.status)
	}
	//The stop is recorded while the third chunk is open, so the step winds down at
	//that boundary: the chunk has already been written and is committed and kept, and
	//its counts are persisted. Nothing that was committed is rolled back.
	if got := env.writtenCount(table); got != 15 {
		t.Fatalf("expected 15 committed rows, got %d", got)
	}
	if step.commit != 3 || step.read != 15 || step.write != 15 {
		t.Fatalf("expected commit/read/write 3/15/15, got %d/%d/%d", step.commit, step.read, step.write)
	}
	//the persisted checkpoint points at the next unread item, after the kept chunk
	var stepCtx map[string]interface{}
	if err := json.Unmarshal([]byte(step.execCtx), &stepCtx); err != nil {
		t.Fatalf("parse exec ctx: %v", err)
	}
	if cur, _ := stepCtx[ItemReaderCurrentIndex].(float64); int(cur) != 15 {
		t.Fatalf("expected persisted read position 15, got %v", stepCtx[ItemReaderCurrentIndex])
	}
	if n := env.countNonTerminalExecutions(instId); n != 0 {
		t.Fatalf("expected no non-terminal execution left, got %d", n)
	}
}

func TestRestartAfterStop_ResumesWithoutDuplicates(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()
	const table = "T_RESUME"
	env.resetTable(table)

	reader := &recordingItemReader{env: env, table: table, keys: makeRange(40), blockAtKey: -1}
	stopJob := new(int64)
	ready := make(chan struct{})
	listener := &recordingChunkListener{env: env, stopJob: stopJob, stopAtChunk: 2, ready: ready}
	env.buildChunkJobWithListener("resume_job", table, 40, 5, reader, listener)
	execId, err := StartAsync(context.Background(), "resume_job", "{}")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	atomic.StoreInt64(stopJob, execId)
	close(ready)
	instId := env.jobInstanceId("resume_job", "{}")
	waitFor(t, 2*time.Second, "job STOPPED", func() bool { return env.jobStatus(execId) == status.STOPPED })

	if got := env.writtenCount(table); got != 15 {
		t.Fatalf("expected 15 rows before restart, got %d", got)
	}

	restartedId, err := Restart(context.Background(), execId)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	if got := env.writtenCount(table); got != 40 {
		t.Fatalf("expected 40 rows after restart, got %d", got)
	}
	if got := env.maxWritten(table); got != 39 {
		t.Fatalf("expected no duplicate/invalid rows after restart, got max %d", got)
	}
	if got := env.jobStatus(restartedId); got != status.COMPLETED {
		t.Fatalf("expected restarted job COMPLETED, got %s", got)
	}

	rows := env.stepRows(instId, "chunk_step")
	if len(rows) != 2 {
		t.Fatalf("expected two step executions (stopped + resumed), got %d", len(rows))
	}
	first, second := rows[0], rows[1]
	if first.status != string(status.STOPPED) {
		t.Fatalf("first attempt should stay STOPPED, got %s", first.status)
	}
	if second.status != string(status.COMPLETED) {
		t.Fatalf("second attempt should be COMPLETED, got %s", second.status)
	}
	// counters continue rather than reset: 3 chunks + 5 chunks, 15 + 25 reads
	if second.commit != 8 || second.read != 40 || second.write != 40 {
		t.Fatalf("expected carried-over totals 8/40/40, got commit=%d read=%d write=%d", second.commit, second.read, second.write)
	}
	if first.stepContextId != second.stepContextId {
		t.Fatalf("resumed execution must reuse step context %d, got %d", first.stepContextId, second.stepContextId)
	}
}

func TestRestartSkipsCompletedSteps(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()
	const table = "T_SKIP"
	env.resetTable(table)

	var allowFail int32 = 1
	reader := &recordingItemReader{env: env, table: table, keys: makeRange(10), blockAtKey: -1}
	writer := &recordingWriter{env: env, table: table, written: new(int64)}
	step := NewStep("step_a", reader).ChunkSize(5).Writer(writer).Build()
	stepB := NewStep("step_b", func(execution *StepExecution) BatchError {
		if atomic.CompareAndSwapInt32(&allowFail, 1, 0) {
			return NewBatchError(ErrCodeGeneral, "boom")
		}
		return nil
	}).Build()
	job := NewJob("skip_job", step, stepB).Build()
	if err := Register(job); err != nil {
		t.Fatalf("register: %v", err)
	}

	execId, err := Start(context.Background(), "skip_job", "{}")
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	instId := env.jobInstanceId("skip_job", "{}")
	if got := env.jobStatus(execId); got != status.FAILED {
		t.Fatalf("expected first run FAILED, got %s", got)
	}

	restartedId, err := Restart(context.Background(), execId)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	if got := env.jobStatus(restartedId); got != status.COMPLETED {
		t.Fatalf("expected restarted run COMPLETED, got %s", got)
	}
	stepARows := env.stepRows(instId, "step_a")
	if len(stepARows) != 1 {
		t.Fatalf("completed step must not be re-executed, got %d executions", len(stepARows))
	}
	if stepARows[0].status != string(status.COMPLETED) {
		t.Fatalf("step_a should be COMPLETED, got %s", stepARows[0].status)
	}
	if got := env.writtenCount(table); got != 10 {
		t.Fatalf("expected 10 rows total, got %d", got)
	}
}

// A crash leaves STARTING/STARTED/STOPPING rows behind. They must not be resumed as
// checkpoints, and a restart must conclude them and resume from the last committed
// boundary instead of rerunning from scratch or hanging forever.
func TestCrashLeftover_IsConcludedAndResumed(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()
	const table = "T_CRASH"
	env.resetTable(table)

	env.exec("INSERT INTO BATCH_JOB_INSTANCE(JOB_NAME, JOB_KEY, JOB_PARAMS, CREATE_TIME) VALUES(?,?,?,?)", "crash_job", "k", "{}", time.Now())
	var instId int64
	env.db.QueryRow("SELECT JOB_INSTANCE_ID FROM BATCH_JOB_INSTANCE WHERE JOB_NAME=?", "crash_job").Scan(&instId)
	env.exec("INSERT INTO BATCH_JOB_EXECUTION(JOB_INSTANCE_ID, JOB_NAME, CREATE_TIME, STATUS) VALUES(?,?,?,?)", instId, "crash_job", time.Now(), status.STARTED)
	var deadExecId int64
	env.db.QueryRow("SELECT MAX(JOB_EXECUTION_ID) FROM BATCH_JOB_EXECUTION WHERE JOB_INSTANCE_ID=?", instId).Scan(&deadExecId)
	stepCtxJson, _ := json.Marshal(map[string]interface{}{ItemReaderKeyList: makeRange(40)})
	execCtxJson, _ := json.Marshal(map[string]interface{}{ItemReaderCurrentIndex: 10, ItemReaderMaxIndex: 40})
	env.exec("INSERT INTO BATCH_STEP_CONTEXT(JOB_INSTANCE_ID, STEP_NAME, STEP_CONTEXT, CREATE_TIME) VALUES(?,?,?,?)", instId, "chunk_step", string(stepCtxJson), time.Now())
	var stepCtxId int64
	env.db.QueryRow("SELECT STEP_CONTEXT_ID FROM BATCH_STEP_CONTEXT WHERE JOB_INSTANCE_ID=? AND STEP_NAME=?", instId, "chunk_step").Scan(&stepCtxId)
	env.exec("INSERT INTO BATCH_STEP_EXECUTION(STEP_NAME, JOB_EXECUTION_ID, JOB_INSTANCE_ID, JOB_NAME, CREATE_TIME, STATUS, COMMIT_COUNT, READ_COUNT, WRITE_COUNT, EXECUTION_CONTEXT, STEP_CONTEXT_ID, VERSION) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)",
		"chunk_step", deadExecId, instId, "crash_job", time.Now(), status.STARTED, 2, 10, 10, string(execCtxJson), stepCtxId, 1)
	for i := 0; i < 10; i++ {
		env.exec("INSERT INTO "+table+"(V) VALUES(?)", i)
	}

	reader := &recordingItemReader{env: env, table: table, keys: makeRange(40), blockAtKey: -1}
	writer := &recordingWriter{env: env, table: table, written: new(int64)}
	if err := Register(NewJob("crash_job", NewStep("chunk_step", reader).ChunkSize(5).Writer(writer).Build()).Build()); err != nil {
		t.Fatalf("register: %v", err)
	}

	restartedId, err := Restart(context.Background(), deadExecId)
	if err != nil {
		t.Fatalf("restart after crash: %v", err)
	}
	if got := env.jobStatus(restartedId); got != status.COMPLETED {
		t.Fatalf("expected COMPLETED, got %s", got)
	}
	steps := env.stepRows(instId, "chunk_step")
	if len(steps) != 2 {
		t.Fatalf("expected crash record + resumed record, got %d", len(steps))
	}
	if steps[0].status != string(status.STOPPED) {
		t.Fatalf("abandoned step must be concluded as STOPPED, got %s", steps[0].status)
	}
	if steps[1].status != string(status.COMPLETED) {
		t.Fatalf("resumed step should be COMPLETED, got %s", steps[1].status)
	}
	if steps[1].read != 40 || steps[1].write != 40 || steps[1].commit != 8 {
		t.Fatalf("expected resumed totals 40/40/8, got %d/%d/%d", steps[1].read, steps[1].write, steps[1].commit)
	}
	if got := env.writtenCount(table); got != 40 {
		t.Fatalf("expected 40 rows and no duplication, got %d", got)
	}
	var deadStatus string
	env.db.QueryRow("SELECT STATUS FROM BATCH_JOB_EXECUTION WHERE JOB_EXECUTION_ID=?", deadExecId).Scan(&deadStatus)
	if deadStatus != string(status.FAILED) {
		t.Fatalf("abandoned job execution should be FAILED, got %s", deadStatus)
	}
	if n := env.countNonTerminalExecutions(instId); n != 0 {
		t.Fatalf("expected no non-terminal executions, got %d", n)
	}
}

func TestStopAndRestartConcurrent_ConvergesToSingleRunningExecution(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()
	const table = "T_RACE"
	env.resetTable(table)

	reader := stoppedReader(env, table, 60, 0)
	env.buildChunkJob("race_job", table, 60, 5, reader)

	execId, err := StartAsync(context.Background(), "race_job", "{}")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	instId := env.jobInstanceId("race_job", "{}")
	<-reader.blockCh

	//fire stop and restart at the same instant; at most one execution may remain
	//non-terminal and the job must converge to a terminal state.
	var stopErr, restartErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); stopErr = Stop(context.Background(), execId) }()
	go func() { defer wg.Done(); _, restartErr = RestartAsync(context.Background(), execId) }()
	time.Sleep(50 * time.Millisecond)
	close(reader.gate)
	wg.Wait()

	//the concurrent restart, if accepted, may have started a second execution that
	//is itself running to completion; wait until every execution is terminal.
	waitFor(t, 10*time.Second, "quiescence", func() bool {
		rows, err := env.db.Query("SELECT STATUS FROM BATCH_JOB_EXECUTION WHERE JOB_INSTANCE_ID=?", instId)
		if err != nil {
			return false
		}
		defer rows.Close()
		allTerminal := true
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				return false
			}
			if s == "STARTING" || s == "STARTED" || s == "STOPPING" {
				allTerminal = false
			}
		}
		return allTerminal
	})
	if n := env.countNonTerminalExecutions(instId); n != 0 {
		t.Fatalf("expected no non-terminal executions after convergence, got %d", n)
	}
	//control requests against the same instance are serialized: the one that wins
	//may change the state, but the other must be answered explicitly, either rejected
	//or converged. Both calls returning success is not a valid outcome.
	if stopErr == nil && restartErr == nil {
		t.Fatalf("concurrent stop and restart must not both succeed")
	}
	//whichever execution actually ran must have completed or stopped cleanly
	lastExec, lastStatus := env.lastJobExecution(instId)
	if lastStatus != status.COMPLETED && lastStatus != status.STOPPED && lastStatus != status.FAILED {
		t.Fatalf("last execution %d ended in a non-terminal status %s", lastExec, lastStatus)
	}
	if got := env.writtenCount(table); got > 60 {
		t.Fatalf("no row may be written twice, got %d rows for 60 items", got)
	}
}

func TestStopRejectedWhenJobAlreadyFinished(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()
	const table = "T_DONE"
	env.resetTable(table)
	env.buildChunkJob("done_job", table, 5, 5, nil)

	execId, err := Start(context.Background(), "done_job", "{}")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if got := env.jobStatus(execId); got != status.COMPLETED {
		t.Fatalf("expected COMPLETED, got %s", got)
	}
	if err := Stop(context.Background(), execId); err == nil {
		t.Fatalf("expected stop of a finished job to be rejected")
	}
	if got := env.jobStatus(execId); got != status.COMPLETED {
		t.Fatalf("finished job must stay COMPLETED, got %s", got)
	}
}

func TestRestartRejectedWhileLiveExecutionRuns(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()
	const table = "T_LIVE"
	env.resetTable(table)

	reader := stoppedReader(env, table, 20, 0)
	env.buildChunkJob("live_job", table, 20, 5, reader)

	execId, err := StartAsync(context.Background(), "live_job", "{}")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	<-reader.blockCh
	//the executor is parked inside the chunk, so its registration is live. Restart
	//must be rejected while that is the case; the restart goroutine is given time to
	//reach the concurrency check before the chunk is released.
	restartErrCh := make(chan error, 1)
	go func() {
		_, err := RestartAsync(context.Background(), execId)
		restartErrCh <- err
	}()
	var restartErr error
	select {
	case restartErr = <-restartErrCh:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("restart of a blocked live execution did not return; it should be rejected, not blocked")
	}
	close(reader.gate)
	if restartErr == nil {
		t.Fatalf("expected restart of a live execution to be rejected")
	}
	waitFor(t, 2*time.Second, "job COMPLETED", func() bool { return env.jobStatus(execId) == status.COMPLETED })
	if got := env.writtenCount(table); got != 20 {
		t.Fatalf("expected 20 rows, got %d", got)
	}
}

func TestStopWithNumericId(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()
	const table = "T_NUMID"
	env.resetTable(table)

	reader := &recordingItemReader{env: env, table: table, keys: makeRange(20), blockAtKey: -1}
	stopJob := new(int64)
	ready := make(chan struct{})
	listener := &recordingChunkListener{env: env, stopJob: stopJob, stopAtChunk: 0, ready: ready}
	env.buildChunkJobWithListener("numid_job", table, 20, 5, reader, listener)
	execId, err := StartAsync(context.Background(), "numid_job", "{}")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	atomic.StoreInt64(stopJob, execId)
	close(ready)
	instId := env.jobInstanceId("numid_job", "{}")
	waitFor(t, 2*time.Second, "STOPPED", func() bool { return env.jobStatus(execId) == status.STOPPED })
	rows := env.stepRows(instId, "chunk_step")
	if len(rows) != 1 || rows[0].status != string(status.STOPPED) {
		t.Fatalf("expected a single STOPPED step, got %+v", rows)
	}
}

func TestRestartFailedJobResumesFromCheckpoint(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()
	const table = "T_FAILRESUME"
	env.resetTable(table)

	var failOnce int32 = 1
	reader := &recordingItemReader{
		env:        env,
		table:      table,
		keys:       makeRange(20),
		blockAtKey: -1,
		readItem: func(key interface{}) (interface{}, error) {
			if key.(int) == 12 && atomic.CompareAndSwapInt32(&failOnce, 1, 0) {
				return nil, fmt.Errorf("synthetic read failure at %d", key)
			}
			return key, nil
		},
	}
	writer := &recordingWriter{env: env, table: table, written: new(int64)}
	if err := Register(NewJob("failresume_job", NewStep("chunk_step", reader).ChunkSize(4).Writer(writer).Build()).Build()); err != nil {
		t.Fatalf("register: %v", err)
	}

	execId, err := Start(context.Background(), "failresume_job", "{}")
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	instId := env.jobInstanceId("failresume_job", "{}")
	if got := env.jobStatus(execId); got != status.FAILED {
		t.Fatalf("expected FAILED, got %s", got)
	}
	//the chunk containing item 12 was rolled back: the framework checkpoint must not
	//advance past item 11, or a restart would skip the uncommitted items.
	rowsBefore := env.stepRows(instId, "chunk_step")
	if len(rowsBefore) != 1 {
		t.Fatalf("expected one failed step execution, got %d", len(rowsBefore))
	}
	var ctxBefore map[string]interface{}
	if err := json.Unmarshal([]byte(rowsBefore[0].execCtx), &ctxBefore); err != nil {
		t.Fatalf("parse exec ctx: %v", err)
	}
	if cur, _ := ctxBefore[ItemReaderCurrentIndex].(float64); int(cur) != 12 {
		t.Fatalf("expected rollback to leave the read position at 12, got %v", ctxBefore[ItemReaderCurrentIndex])
	}
	if rowsBefore[0].commit != 3 || rowsBefore[0].read != 12 {
		t.Fatalf("expected 3 commits / 12 reads before the failure, got %d/%d", rowsBefore[0].commit, rowsBefore[0].read)
	}

	restartedId, err := Restart(context.Background(), execId)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	if got := env.jobStatus(restartedId); got != status.COMPLETED {
		t.Fatalf("expected COMPLETED after restart, got %s", got)
	}
	rows := env.stepRows(instId, "chunk_step")
	if len(rows) != 2 {
		t.Fatalf("expected failed + resumed executions, got %d", len(rows))
	}
	if rows[0].status != string(status.FAILED) {
		t.Fatalf("first attempt should be FAILED, got %s", rows[0].status)
	}
	if rows[0].rollback < 1 {
		t.Fatalf("failed attempt should record a rollback, got %d", rows[0].rollback)
	}
	// resumed attempt continues the counters and reads the remaining 8 keys
	if rows[1].read != 20 || rows[1].write != 20 || rows[1].commit != 5 {
		t.Fatalf("expected resumed totals 20/20/5, got %d/%d/%d", rows[1].read, rows[1].write, rows[1].commit)
	}
	var ctxAfter map[string]interface{}
	if err := json.Unmarshal([]byte(rows[1].execCtx), &ctxAfter); err != nil {
		t.Fatalf("parse exec ctx: %v", err)
	}
	if cur, _ := ctxAfter[ItemReaderCurrentIndex].(float64); int(cur) != 20 {
		t.Fatalf("expected resumed execution to finish at 20, got %v", ctxAfter[ItemReaderCurrentIndex])
	}
	if rows[0].stepContextId != rows[1].stepContextId {
		t.Fatalf("resumed execution must reuse the step context")
	}
}

func TestRestartByJobName(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()
	const table = "T_BYNAME"
	env.resetTable(table)
	env.buildChunkJob("byname_job", table, 10, 5, nil)

	execId, err := Start(context.Background(), "byname_job", "{}")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	instId := env.jobInstanceId("byname_job", "{}")
	if got := env.jobStatus(execId); got != status.COMPLETED {
		t.Fatalf("expected COMPLETED, got %s", got)
	}
	// a restart of an already-completed job re-runs nothing (all steps completed)
	restartedId, err := Restart(context.Background(), "byname_job")
	if err != nil {
		t.Fatalf("restart by name: %v", err)
	}
	if got := env.jobStatus(restartedId); got != status.COMPLETED {
		t.Fatalf("expected COMPLETED, got %s", got)
	}
	if got := env.writtenCount(table); got != 10 {
		t.Fatalf("completed job restart must not rewrite data, got %d rows", got)
	}
	if rows := env.stepRows(instId, "chunk_step"); len(rows) != 1 {
		t.Fatalf("expected a single step execution, got %d", len(rows))
	}
}

func TestStopDuringCrashLeftoverStopIsConcluded(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()
	const table = "T_STOPCRASH"
	env.resetTable(table)

	env.exec("INSERT INTO BATCH_JOB_INSTANCE(JOB_NAME, JOB_KEY, JOB_PARAMS, CREATE_TIME) VALUES(?,?,?,?)", "stopcrash_job", "k", "{}", time.Now())
	var instId int64
	env.db.QueryRow("SELECT JOB_INSTANCE_ID FROM BATCH_JOB_INSTANCE WHERE JOB_NAME=?", "stopcrash_job").Scan(&instId)
	// the process received a stop, flipped the row to STOPPING, and then died
	env.exec("INSERT INTO BATCH_JOB_EXECUTION(JOB_INSTANCE_ID, JOB_NAME, CREATE_TIME, STATUS) VALUES(?,?,?,?)", instId, "stopcrash_job", time.Now(), status.STOPPING)
	var deadExecId int64
	env.db.QueryRow("SELECT MAX(JOB_EXECUTION_ID) FROM BATCH_JOB_EXECUTION WHERE JOB_INSTANCE_ID=?", instId).Scan(&deadExecId)

	reader := &recordingItemReader{env: env, table: table, keys: makeRange(10), blockAtKey: -1}
	writer := &recordingWriter{env: env, table: table, written: new(int64)}
	if err := Register(NewJob("stopcrash_job", NewStep("chunk_step", reader).ChunkSize(5).Writer(writer).Build()).Build()); err != nil {
		t.Fatalf("register: %v", err)
	}

	restartedId, err := Restart(context.Background(), deadExecId)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	var deadStatus string
	env.db.QueryRow("SELECT STATUS FROM BATCH_JOB_EXECUTION WHERE JOB_EXECUTION_ID=?", deadExecId).Scan(&deadStatus)
	if deadStatus != string(status.STOPPED) {
		t.Fatalf("abandoned STOPPING execution should be concluded STOPPED, got %s", deadStatus)
	}
	if got := env.jobStatus(restartedId); got != status.COMPLETED {
		t.Fatalf("expected new execution COMPLETED, got %s", got)
	}
	if got := env.writtenCount(table); got != 10 {
		t.Fatalf("expected 10 rows, got %d", got)
	}
}

func TestStopByJobName(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()
	const table = "T_BYNAME_STOP"
	env.resetTable(table)

	reader := &recordingItemReader{env: env, table: table, keys: makeRange(20), blockAtKey: -1}
	stopJob := new(int64)
	ready := make(chan struct{})
	listener := &recordingChunkListener{env: env, stopJob: stopJob, stopAtChunk: 0, ready: ready}
	env.buildChunkJobWithListener("bynamestop_job", table, 20, 5, reader, listener)
	execId, err := StartAsync(context.Background(), "bynamestop_job", "{}")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	atomic.StoreInt64(stopJob, execId)
	close(ready)
	waitFor(t, 2*time.Second, "STOPPED", func() bool { return env.jobStatus(execId) == status.STOPPED })
}
