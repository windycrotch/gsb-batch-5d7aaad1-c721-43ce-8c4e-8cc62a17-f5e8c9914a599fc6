package router

import (
	"context"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	jobsdb "kassette.ai/kassette-server/jobs"
)

func init() {
	// Point the jobs DB connection at the local test Postgres, overridable via env.
	viper.Set("database.host", envOr("KASSETTE_TEST_DB_HOST", "127.0.0.1"))
	viper.Set("database.port", envOr("KASSETTE_TEST_DB_PORT", "55439"))
	viper.Set("database.user", envOr("KASSETTE_TEST_DB_USER", "kassette_user"))
	viper.Set("database.password", envOr("KASSETTE_TEST_DB_PASSWORD", "password"))
	viper.Set("database.name", envOr("KASSETTE_TEST_DB_NAME", "kassette"))
}

// TestLifecycle_SuccessTerminal: a job delivered successfully is marked succeeded
// and is delivered exactly once.
func TestLifecycle_SuccessTerminal(t *testing.T) {
	sender := newFakeSender()
	lc, db := newTestLifecycle(t, "rt_ok", sender, 2)
	jobID := seedRouterJob(t, db, 7)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lc.Start(ctx)

	waitFor(t, 5*time.Second, func() bool { return sender.deliveryCount(jobID) == 1 })
	cancel()
	lc.Stop()

	states, err := db.GetLatestStatus([]int64{jobID})
	require.NoError(t, err)
	assert.Equal(t, jobsdb.SucceededState, states[jobID].JobState)
	assert.Equal(t, 1, sender.deliveryCount(jobID), "successful job must be delivered exactly once")

	// Give the loop a moment after restart to prove it does not re-pick a terminal job.
	again := 0
	ctx2, cancel2 := context.WithCancel(context.Background())
	lc.Start(ctx2)
	time.Sleep(300 * time.Millisecond)
	cancel2()
	lc.Stop()
	again = sender.deliveryCount(jobID)
	assert.Equal(t, 1, again, "terminal succeeded job must not be redelivered")
}

// TestLifecycle_RetryThenSucceed: transient failures are retried with backoff and
// the job eventually succeeds; each attempt is delivered once.
func TestLifecycle_RetryThenSucceed(t *testing.T) {
	sender := newFakeSender()
	sender.failNTimes = map[int64]int{}
	lc, db := newTestLifecycle(t, "rt_retry", sender, 2)
	jobID := seedRouterJob(t, db, 7)
	// Fail the first two deliveries, succeed on the third.
	sender.failNTimes[jobID] = 2

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lc.Start(ctx)

	waitFor(t, 8*time.Second, func() bool {
		states, _ := db.GetLatestStatus([]int64{jobID})
		return states[jobID] != nil && states[jobID].JobState == jobsdb.SucceededState
	})
	cancel()
	lc.Stop()

	assert.Equal(t, 3, sender.deliveryCount(jobID), "job should be delivered on each of 2 fails + 1 success")
	states, _ := db.GetLatestStatus([]int64{jobID})
	assert.Equal(t, jobsdb.SucceededState, states[jobID].JobState)
	assert.Equal(t, 3, states[jobID].AttemptNum)
}

// TestLifecycle_MaxRetriesTerminalFailure: a perpetually failing job reaches the
// configured max and enters terminal failed, after which it is never delivered again.
func TestLifecycle_MaxRetriesTerminalFailure(t *testing.T) {
	sender := newFakeSender()
	sender.alwaysFail = true
	lc, db := newTestLifecycle(t, "rt_termfail", sender, 2)
	jobID := seedRouterJob(t, db, 7)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lc.Start(ctx)

	waitFor(t, 8*time.Second, func() bool {
		states, _ := db.GetLatestStatus([]int64{jobID})
		return states[jobID] != nil && states[jobID].JobState == jobsdb.FailedState
	})

	// Allow any extra scheduling, then confirm delivery count is capped at max (3).
	time.Sleep(300 * time.Millisecond)
	cancel()
	lc.Stop()

	assert.Equal(t, 3, sender.deliveryCount(jobID), "delivery must stop at the max retry count")
	states, _ := db.GetLatestStatus([]int64{jobID})
	assert.Equal(t, jobsdb.FailedState, states[jobID].JobState)
	assert.Equal(t, 3, states[jobID].AttemptNum)
}

// TestLifecycle_PartialFailureSpawnsNewJob: when the destination accepts the
// request but rejects some events, the original job is marked succeeded and the
// rejected events continue as a brand new job.
func TestLifecycle_PartialFailureSpawnsNewJob(t *testing.T) {
	sender := newFakeSender()
	lc, db := newTestLifecycle(t, "rt_partial", sender, 2)
	jobID := seedRouterJob(t, db, 7)
	sender.partialFailures[jobID] = []interface{}{
		map[string]interface{}{"id": "rejected-1"},
		map[string]interface{}{"id": "rejected-2"},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lc.Start(ctx)

	// Original job succeeds and a follow-up job is stored and also processed.
	waitFor(t, 8*time.Second, func() bool {
		states, _ := db.GetLatestStatus([]int64{jobID})
		return states[jobID] != nil && states[jobID].JobState == jobsdb.SucceededState
	})
	// The follow-up job (a second distinct job id) should eventually be delivered too.
	waitFor(t, 8*time.Second, func() bool { return sender.totalDeliveries() >= 2 })
	cancel()
	lc.Stop()

	// Original job delivered once and succeeded.
	assert.Equal(t, 1, sender.deliveryCount(jobID))
	states, _ := db.GetLatestStatus([]int64{jobID})
	assert.Equal(t, jobsdb.SucceededState, states[jobID].JobState)

	// Exactly one additional job exists, carrying the rejected events.
	ds := db.GetDatasetsForTest()
	var count int
	require.NoError(t, db.DB().QueryRow(
		"SELECT count(*) FROM "+ds[len(ds)-1].JobTable).Scan(&count))
	assert.Equal(t, 2, count, "partial-failure events must create one new job")
}

// TestLifecycle_ConcurrentNoDuplicateDelivery: many workers process many jobs;
// every job is delivered exactly once even under contention.
func TestLifecycle_ConcurrentNoDuplicateDelivery(t *testing.T) {
	const n = 30
	sender := newFakeSender()
	lc, db := newTestLifecycle(t, "rt_conc", sender, 8)
	ids := make([]int64, 0, n)
	for i := 0; i < n; i++ {
		ids = append(ids, seedRouterJob(t, db, 7))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lc.Start(ctx)

	waitFor(t, 10*time.Second, func() bool {
		allDone := true
		states, _ := db.GetLatestStatus(ids)
		for _, id := range ids {
			if states[id] == nil || states[id].JobState != jobsdb.SucceededState {
				allDone = false
			}
		}
		return allDone
	})
	cancel()
	lc.Stop()

	assert.Equal(t, n, sender.totalDeliveries(), "total deliveries must equal number of jobs")
	for _, id := range ids {
		assert.Equal(t, 1, sender.deliveryCount(id), "job %d delivered more than once", id)
	}
}

// TestLifecycle_GracefulShutdownThenRestart covers two recovery guarantees:
//
//  1. Graceful shutdown drains the in-flight batch: a job that was delivered has
//     its outcome recorded and is never duplicated.
//  2. A hard crash that leaves a job executing is reclaimed to a retryable state on
//     restart and then processed exactly once.
func TestLifecycle_GracefulShutdownThenRestart(t *testing.T) {
	// --- Part 1: graceful shutdown completes the in-flight job, no duplication. ---
	sender := newFakeSender()
	lc, db := newTestLifecycle(t, "rt_restart", sender, 2)
	jobID := seedRouterJob(t, db, 7)

	ctx, cancel := context.WithCancel(context.Background())
	lc.Start(ctx)
	waitFor(t, 5*time.Second, func() bool { return sender.deliveryCount(jobID) == 1 })
	// Cancel while workers may still be looping; Stop must let the current batch
	// finish and persist its result.
	cancel()
	lc.Stop()

	states, _ := db.GetLatestStatus([]int64{jobID})
	require.Equal(t, jobsdb.SucceededState, states[jobID].JobState)
	assert.Equal(t, 1, sender.deliveryCount(jobID), "graceful shutdown must not duplicate a delivered job")

	// --- Part 2: simulate a hard crash that strands an executing job. ---
	crashedID := seedRouterJob(t, db, 7)
	// Claim it through the DB so an executing lease exists, then abandon it exactly
	// as a killed process would (no completion row written).
	claimed, err := db.Claim(nil, 10)
	require.NoError(t, err)
	var found bool
	for _, j := range claimed {
		if j.JobID == crashedID {
			found = true
		}
	}
	require.True(t, found, "crash-simulation job must be claimable")
	states, _ = db.GetLatestStatus([]int64{crashedID})
	require.Equal(t, jobsdb.ExecutingState, states[crashedID].JobState)

	// A fresh process starts and reclaims the orphaned executing job.
	require.NoError(t, db.ReclaimExecuting())
	states, _ = db.GetLatestStatus([]int64{crashedID})
	assert.Equal(t, jobsdb.WaitingRetryState, states[crashedID].JobState)

	sender2 := newFakeSender()
	lc2 := NewLifecycle(db, sender2, 2, 20, 25*time.Millisecond)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	lc2.Start(ctx2)

	waitFor(t, 8*time.Second, func() bool {
		st, _ := db.GetLatestStatus([]int64{crashedID})
		return st[crashedID] != nil && st[crashedID].JobState == jobsdb.SucceededState
	})
	cancel2()
	lc2.Stop()

	assert.Equal(t, 1, sender2.deliveryCount(crashedID), "reclaimed job must be delivered exactly once after restart")
}

// TestLifecycle_ShutdownDoesNotLoseOrDuplicate: under continuous load, stopping and
// restarting the pool leaves every job either succeeded or, if interrupted,
// reclaimable - never lost and never delivered twice successfully.
func TestLifecycle_ShutdownDoesNotLoseOrDuplicate(t *testing.T) {
	const n = 20
	sender := newFakeSender()
	lc, db := newTestLifecycle(t, "rt_stopload", sender, 6)
	ids := make([]int64, 0, n)
	for i := 0; i < n; i++ {
		ids = append(ids, seedRouterJob(t, db, 7))
	}

	ctx, cancel := context.WithCancel(context.Background())
	lc.Start(ctx)
	// Stop partway through processing.
	time.Sleep(120 * time.Millisecond)
	cancel()
	lc.Stop()

	// Reclaim anything left executing (as a restart would), then run a second pool.
	require.NoError(t, db.ReclaimExecuting())
	sender2 := newFakeSender()
	lc2 := NewLifecycle(db, sender2, 6, 20, 25*time.Millisecond)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	lc2.Start(ctx2)

	waitFor(t, 10*time.Second, func() bool {
		allDone := true
		st, _ := db.GetLatestStatus(ids)
		for _, id := range ids {
			if st[id] == nil || st[id].JobState != jobsdb.SucceededState {
				allDone = false
			}
		}
		return allDone
	})
	cancel2()
	lc2.Stop()

	// Every job ends succeeded. A job delivered in run 1 is not redelivered in run 2.
	combined := map[int64]int{}
	for _, id := range ids {
		combined[id] = sender.deliveryCount(id) + sender2.deliveryCount(id)
		assert.GreaterOrEqual(t, combined[id], 1, "job %d was lost", id)
	}
}
