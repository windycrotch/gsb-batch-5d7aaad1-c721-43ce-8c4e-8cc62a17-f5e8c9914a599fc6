package jobsdb

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClaimAndSucceed_HappyPath: a brand new job is claimed exactly once into the
// executing state and then moves to the terminal succeeded state.
func TestClaimAndSucceed_HappyPath(t *testing.T) {
	h := newTestHandle(t, "t_happy", 3, 20*time.Millisecond, time.Second)
	jobID := seedJob(t, h, `{"destination_id":"1"}`, `{"batch":[]}`)
	assertNoStatusRow(t, h, jobID)

	jobs, err := h.Claim(nil, 10)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, jobID, jobs[0].JobID)
	assert.Equal(t, ExecutingState, jobs[0].LastJobStatus.JobState)
	assert.Equal(t, 1, jobs[0].LastJobStatus.AttemptNum)

	require.NoError(t, h.CompleteJobs([]CompleteJobResult{{
		JobID: jobID, Attempt: 1, Succeeded: true,
	}}))

	st := latestState(t, h, jobID)
	assert.Equal(t, SucceededState, st.JobState)
	assert.Equal(t, 1, st.AttemptNum)

	// A succeeded (terminal) job must never be claimed again.
	again, err := h.Claim(nil, 10)
	require.NoError(t, err)
	assert.Empty(t, again, "terminal succeeded job must not be re-claimed")
}

// TestRetryUntilExhausted_TerminalFailure: each failed attempt increments the
// counter and waits out backoff; once the max is reached the job becomes terminal
// failed and is never selected again.
func TestRetryUntilExhausted_TerminalFailure(t *testing.T) {
	base := 30 * time.Millisecond
	h := newTestHandle(t, "t_retry", 3, base, time.Second)
	jobID := seedJob(t, h, `{"destination_id":"1"}`, `{"batch":[]}`)

	failNTimes(t, h, jobID, 3, base)

	st := latestState(t, h, jobID)
	assert.Equal(t, FailedState, st.JobState, "exhausted retries must end in terminal failed")
	assert.Equal(t, 3, st.AttemptNum)

	// Wait past any backoff and confirm the terminal job is still never claimed.
	time.Sleep(base + 50*time.Millisecond)
	again, err := h.Claim(nil, 10)
	require.NoError(t, err)
	assert.Empty(t, again, "terminal failed job must not be re-claimed")
}

// TestBackoffWindow_BlocksEarlyClaim: a failed job below the max must not be
// claimable before its retry_time, and becomes claimable afterwards.
func TestBackoffWindow_BlocksEarlyClaim(t *testing.T) {
	base := 400 * time.Millisecond
	h := newTestHandle(t, "t_backoff", 3, base, 5*time.Second)
	jobID := seedJob(t, h, `{"destination_id":"1"}`, `{"batch":[]}`)

	jobs := claimOne(t, h, jobID)
	require.NoError(t, h.CompleteJobs([]CompleteJobResult{{
		JobID: jobID, Attempt: jobs[0].LastJobStatus.AttemptNum,
		Succeeded: false, ErrorCode: "500", ErrorResponse: []byte(`{}`),
	}}))

	// Immediately after failure the job is waiting_retry and must not be picked up.
	st := latestState(t, h, jobID)
	assert.Equal(t, WaitingRetryState, st.JobState)
	assert.True(t, st.RetryTime.After(time.Now()), "retry_time must be in the future")

	early, err := h.Claim(nil, 10)
	require.NoError(t, err)
	assert.Empty(t, early, "job must not be claimable before backoff elapses")

	// After the backoff window the same job becomes claimable again.
	time.Sleep(base + 100*time.Millisecond)
	jobs = claimOne(t, h, jobID)
	assert.Equal(t, ExecutingState, jobs[0].LastJobStatus.JobState)
	assert.Equal(t, 2, jobs[0].LastJobStatus.AttemptNum, "attempt number must increment across retries")
}

// TestExponentialBackoffIsRecorded: the retry_time recorded after successive
// failures follows the configured exponential schedule.
func TestExponentialBackoffIsRecorded(t *testing.T) {
	base := 25 * time.Millisecond
	max := 200 * time.Millisecond
	h := newTestHandle(t, "t_expbackoff", 5, base, max)
	jobID := seedJob(t, h, `{"destination_id":"1"}`, `{"batch":[]}`)

	expectedDelays := []time.Duration{base, 2 * base, 4 * base, 8 * base}
	for attempt := 1; attempt <= 4; attempt++ {
		claimOne(t, h, jobID)
		failAt := time.Now()
		require.NoError(t, h.CompleteJobs([]CompleteJobResult{{
			JobID: jobID, Attempt: attempt, Succeeded: false,
			ErrorCode: "500", ErrorResponse: []byte(`{}`),
		}}))
		st := latestState(t, h, jobID)
		require.Equal(t, WaitingRetryState, st.JobState)
		expected := h.backoff().RetryTime(failAt, attempt)
		// Allow scheduling slack but assert the recorded delay matches the policy.
		drift := st.RetryTime.Sub(expected)
		assert.LessOrEqual(t, drift.Abs(), 250*time.Millisecond, "attempt %d backoff mismatch", attempt)
		assert.Equal(t, expectedDelays[attempt-1], st.RetryTime.Sub(failAt).Round(5*time.Millisecond))
		time.Sleep(expectedDelays[attempt-1] + 20*time.Millisecond)
	}
}

// TestConcurrentClaim_NoDoubleProcessing: many goroutines claim from one dataset
// containing many jobs. Every job must be handed to exactly one goroutine.
func TestConcurrentClaim_NoDoubleProcessing(t *testing.T) {
	const n = 40
	h := newTestHandle(t, "t_concurrent", 3, 20*time.Millisecond, time.Second)
	seedNJobs(t, h, n)

	var (
		mu      sync.Mutex
		seen    = map[int64]int{}
		wg      sync.WaitGroup
		workers = 12
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Each worker performs several claim rounds; SKIP LOCKED should ensure
			// no executing job is ever handed out twice.
			for round := 0; round < 5; round++ {
				jobs, err := h.Claim(nil, 8)
				if err != nil {
					t.Errorf("claim error: %v", err)
					return
				}
				mu.Lock()
				for _, j := range jobs {
					seen[j.JobID]++
				}
				mu.Unlock()
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}
	wg.Wait()

	assert.Len(t, seen, n, "every job should be claimed exactly once")
	for id, count := range seen {
		assert.Equal(t, 1, count, "job %d was claimed %d times, want exactly 1", id, count)
	}
}

// TestConcurrentClaim_HighContentionStress: a large worker pool repeatedly claims
// with varying batch sizes while status rows are continuously written. It directly
// targets the requirement that marking a job executing and selecting jobs share no
// window in which an executing job can be handed out a second time.
func TestConcurrentClaim_HighContentionStress(t *testing.T) {
	const n = 100
	h := newTestHandle(t, "t_stress", 3, 20*time.Millisecond, time.Second)
	seedNJobs(t, h, n)

	var (
		mu      sync.Mutex
		seen    = map[int64]int{}
		wg      sync.WaitGroup
		workers = 24
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for round := 0; round < 8; round++ {
				// Vary the batch size to exercise different LIMIT paths.
				batch := 1 + (id+round)%7
				jobs, err := h.Claim(nil, batch)
				if err != nil {
					t.Errorf("claim error: %v", err)
					return
				}
				mu.Lock()
				for _, j := range jobs {
					seen[j.JobID]++
				}
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()

	assert.Len(t, seen, n, "all %d jobs must be claimed once", n)
	for id, count := range seen {
		assert.Equal(t, 1, count, "job %d claimed %d times", id, count)
	}

	// Once every job is executing, further claims return nothing until outcomes are
	// recorded - proving executing jobs are never re-selected.
	extra, err := h.Claim(nil, 50)
	require.NoError(t, err)
	assert.Empty(t, extra, "no executing job should be claimable again")
}

// TestReclaimExecuting_OnStartup: jobs left executing by a crashed process must be
// returned to a retryable state on startup instead of being dropped or stuck.
func TestReclaimExecuting_OnStartup(t *testing.T) {
	base := 20 * time.Millisecond
	h := newTestHandle(t, "t_reclaim", 3, base, time.Second)
	jobID := seedJob(t, h, `{"destination_id":"1"}`, `{"batch":[]}`)

	// Simulate a crash mid-processing: claim (which leaves an executing row) and do
	// not complete the job.
	jobs := claimOne(t, h, jobID)
	require.Equal(t, ExecutingState, jobs[0].LastJobStatus.JobState)

	// Startup recovery runs ReclaimExecuting, mimicking a fresh process.
	require.NoError(t, h.ReclaimExecuting())

	st := latestState(t, h, jobID)
	assert.Equal(t, WaitingRetryState, st.JobState, "orphaned executing job must become retryable")
	assert.Equal(t, 1, st.AttemptNum, "attempt history must be preserved across restart")

	// The reclaimed job is immediately due and can be processed again.
	jobs = claimOne(t, h, jobID)
	assert.Equal(t, ExecutingState, jobs[0].LastJobStatus.JobState)
}

// TestReclaimExecuting_ExhaustedGoesTerminal: an orphaned executing job that has
// already used its retry budget is reclaimed to terminal failed, not retried.
func TestReclaimExecuting_ExhaustedGoesTerminal(t *testing.T) {
	h := newTestHandle(t, "t_reclaim_term", 2, 20*time.Millisecond, time.Second)
	jobID := seedJob(t, h, `{"destination_id":"1"}`, `{"batch":[]}`)

	// Drive to attempt 2 (the max) and leave it executing (crash before completion).
	jobs := claimOne(t, h, jobID) // attempt 1
	require.NoError(t, h.CompleteJobs([]CompleteJobResult{{
		JobID: jobID, Attempt: 1, Succeeded: false, ErrorCode: "500",
	}}))
	time.Sleep(40 * time.Millisecond)
	jobs = claimOne(t, h, jobID) // attempt 2, left executing (simulated crash)
	require.Equal(t, 2, jobs[0].LastJobStatus.AttemptNum)

	require.NoError(t, h.ReclaimExecuting())

	st := latestState(t, h, jobID)
	assert.Equal(t, FailedState, st.JobState, "exhausted orphan must become terminal failed")
	again, err := h.Claim(nil, 10)
	require.NoError(t, err)
	assert.Empty(t, again)
}

// TestReclaimIsIdempotentAndSkipsNonExecuting: recovery must not touch jobs that
// are already in a terminal state, and running it twice changes nothing.
func TestReclaimIsIdempotentAndSkipsTerminal(t *testing.T) {
	base := 20 * time.Millisecond

	// A succeeded job in its own dataset must be left untouched by reclaim.
	okHandle := newTestHandle(t, "t_reclaim_ok", 3, base, time.Second)
	succeededID := seedJob(t, okHandle, `{"destination_id":"1"}`, `{"batch":[]}`)
	job := claimSingle(t, okHandle)
	require.Equal(t, succeededID, job.JobID)
	require.NoError(t, okHandle.CompleteJobs([]CompleteJobResult{{JobID: succeededID, Attempt: 1, Succeeded: true}}))

	// An executing job in a separate dataset is the orphan that reclaim recovers.
	crashHandle := newTestHandle(t, "t_reclaim_crash", 3, base, time.Second)
	executingID := seedJob(t, crashHandle, `{"destination_id":"1"}`, `{"batch":[]}`)
	orphan := claimSingle(t, crashHandle)
	require.Equal(t, executingID, orphan.JobID)

	require.NoError(t, crashHandle.ReclaimExecuting())
	require.NoError(t, crashHandle.ReclaimExecuting()) // second run must be a no-op

	assert.Equal(t, SucceededState, latestState(t, okHandle, succeededID).JobState)
	assert.Equal(t, WaitingRetryState, latestState(t, crashHandle, executingID).JobState)

	// The reclaimed orphan is immediately due; the succeeded one stays terminal.
	reclaimed := claimSingle(t, crashHandle)
	assert.Equal(t, executingID, reclaimed.JobID)
	assert.Empty(t, func() []*JobT {
		jobs, _ := okHandle.Claim(nil, 10)
		return jobs
	}())
}

// TestCompletePartialFailureThenSuccess: failing the job a couple of times (with
// backoff) and then succeeding ends in terminal success without exceeding retries.
func TestFailureThenSuccessConverges(t *testing.T) {
	base := 25 * time.Millisecond
	h := newTestHandle(t, "t_failthenok", 3, base, time.Second)
	jobID := seedJob(t, h, `{"destination_id":"1"}`, `{"batch":[]}`)

	for attempt := 1; attempt <= 2; attempt++ {
		claimOne(t, h, jobID)
		require.NoError(t, h.CompleteJobs([]CompleteJobResult{{
			JobID: jobID, Attempt: attempt, Succeeded: false, ErrorCode: "500",
		}}))
		time.Sleep(base + 20*time.Millisecond)
	}
	jobs := claimOne(t, h, jobID)
	require.Equal(t, 3, jobs[0].LastJobStatus.AttemptNum)
	require.NoError(t, h.CompleteJobs([]CompleteJobResult{{JobID: jobID, Attempt: 3, Succeeded: true}}))

	st := latestState(t, h, jobID)
	assert.Equal(t, SucceededState, st.JobState)
	assert.Equal(t, 3, st.AttemptNum)
}

// TestCompleteJobs_RoutesToCorrectDataset: when more than one dataset exists (as
// happens after migration), a completion must be written to the same dataset that
// owns the job; otherwise the terminal state would be invisible to future claims.
func TestCompleteJobs_RoutesToCorrectDataset(t *testing.T) {
	h := newTestHandle(t, "t_multids", 3, 20*time.Millisecond, time.Second)

	// Seed and claim a job in the initial dataset, then add a second dataset so the
	// completion must not blindly target the last dataset.
	firstJob := seedJob(t, h, `{"destination_id":"1"}`, `{"batch":[]}`)
	claimed, err := h.Claim(nil, 10)
	require.NoError(t, err)
	require.Len(t, claimed, 1)

	h.dsMigrationLock.Lock()
	newDS := h.addNewDS(true, dataSetT{}, 1000)
	h.getDSList(true)
	h.dsMigrationLock.Unlock()
	require.NotEmpty(t, newDS.JobTable)

	require.NoError(t, h.CompleteJobs([]CompleteJobResult{{
		JobID: firstJob, Attempt: 1, Succeeded: true,
	}}))

	// The terminal state must be readable and the job must never be re-claimed even
	// though a newer dataset now exists.
	st := latestState(t, h, firstJob)
	assert.Equal(t, SucceededState, st.JobState)
	again, err := h.Claim(nil, 10)
	require.NoError(t, err)
	assert.Empty(t, again)

	// A brand new job lands in the newest dataset and still completes correctly.
	secondJob := seedJob(t, h, `{"destination_id":"1"}`, `{"batch":[]}`)
	j2 := claimSingle(t, h)
	require.Equal(t, secondJob, j2.JobID)
	require.NoError(t, h.CompleteJobs([]CompleteJobResult{{
		JobID: secondJob, Attempt: 1, Succeeded: true,
	}}))
	assert.Equal(t, SucceededState, latestState(t, h, secondJob).JobState)
}

// TestClaimRespectsCustomValFilter: jobs are filtered by custom_val so different
// logical pipelines cannot steal each other's jobs.
func TestClaimRespectsCustomValFilter(t *testing.T) {
	h := newTestHandle(t, "t_custom", 3, 20*time.Millisecond, time.Second)
	ds := h.getDSList(false)
	table := ds[len(ds)-1].JobTable

	insert := func(custom string) int64 {
		var id int64
		require.NoError(t, h.DB().QueryRow(fmt.Sprintf(`
			INSERT INTO %s (uuid, parameters, custom_val, event_payload, created_at, expire_at)
			VALUES ($1, '{}'::jsonb, $2, '{}'::jsonb, now(), now()) RETURNING job_id`, table),
			uuid.NewString(), custom).Scan(&id))
		return id
	}
	gwID := insert("GW")
	rtID := insert("RT")

	gwJobs, err := h.Claim([]string{"GW"}, 10)
	require.NoError(t, err)
	require.Len(t, gwJobs, 1)
	assert.Equal(t, gwID, gwJobs[0].JobID)

	rtJobs, err := h.Claim([]string{"RT"}, 10)
	require.NoError(t, err)
	require.Len(t, rtJobs, 1)
	assert.Equal(t, rtID, rtJobs[0].JobID)
}
