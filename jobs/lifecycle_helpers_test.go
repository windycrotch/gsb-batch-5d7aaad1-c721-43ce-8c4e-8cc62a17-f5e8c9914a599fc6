package jobsdb

import (
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testDBConfig reads the connection settings from environment variables, defaulting
// to the local Postgres instance used by this repository's test environment.
func testDBConfig() (host, port, user, password, dbname string) {
	host = envOr("KASSETTE_TEST_DB_HOST", "127.0.0.1")
	port = envOr("KASSETTE_TEST_DB_PORT", "55439")
	user = envOr("KASSETTE_TEST_DB_USER", "kassette_user")
	password = envOr("KASSETTE_TEST_DB_PASSWORD", "password")
	dbname = envOr("KASSETTE_TEST_DB_NAME", "kassette")
	return
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// TestMain configures the connection viper would normally read from config.yaml so
// that HandleT.Setup can build its own connection string.
func TestMain(m *testing.M) {
	host, port, user, password, dbname := testDBConfig()
	viper.Set("database.host", host)
	viper.Set("database.port", port)
	viper.Set("database.user", user)
	viper.Set("database.password", password)
	viper.Set("database.name", dbname)
	viper.Set("jobdb.maxRetryNumber", 3)
	m.Run()
}

// newTestHandle builds a HandleT backed by real Postgres but using a unique table
// prefix per test so datasets never collide. Retry/backoff are set directly on the
// handle (rather than through viper) so tests stay independent and race-free.
func newTestHandle(t *testing.T, prefix string, maxRetries int, base, max time.Duration) *HandleT {
	t.Helper()

	handle := &HandleT{}
	handle.Setup(false, prefix, 0, false, false)
	require.NotNil(t, handle.DB(), "expected a live database connection")

	handle.maxRetryNumber = maxRetries
	handle.retryBackoffBase = base
	handle.retryBackoffMax = max
	t.Cleanup(func() {
		dropHandleTables(t, handle)
		_ = handle.DB().Close()
	})
	return handle
}

func dropHandleTables(t *testing.T, handle *HandleT) {
	t.Helper()
	handle.dsMigrationLock.Lock()
	defer handle.dsMigrationLock.Unlock()
	for _, ds := range handle.getDSList(false) {
		if _, err := handle.DB().Exec(fmt.Sprintf("DROP TABLE IF EXISTS %s CASCADE", ds.JobStatusTable)); err != nil {
			t.Logf("drop status table: %v", err)
		}
		if _, err := handle.DB().Exec(fmt.Sprintf("DROP TABLE IF EXISTS %s CASCADE", ds.JobTable)); err != nil {
			t.Logf("drop job table: %v", err)
		}
	}
}

// seedJob inserts one job row directly and returns its generated job id.
func seedJob(t *testing.T, handle *HandleT, parameters, payload string) int64 {
	t.Helper()
	ds := handle.getDSList(false)
	require.NotEmpty(t, ds)
	var id int64
	err := handle.DB().QueryRow(fmt.Sprintf(`
		INSERT INTO %s (uuid, parameters, custom_val, event_payload, created_at, expire_at)
		VALUES ($1, $2::jsonb, '', $3::jsonb, now(), now()) RETURNING job_id`,
		ds[len(ds)-1].JobTable),
		uuid.NewString(), parameters, payload).Scan(&id)
	require.NoError(t, err)
	return id
}

// seedNJobs inserts n identical jobs and returns their ids.
func seedNJobs(t *testing.T, handle *HandleT, n int) []int64 {
	t.Helper()
	ids := make([]int64, 0, n)
	for i := 0; i < n; i++ {
		ids = append(ids, seedJob(t, handle, `{"destination_id":"1"}`, `{"batch":[]}`))
	}
	return ids
}

// latestState returns the latest status row for a single job.
func latestState(t *testing.T, handle *HandleT, jobID int64) *JobStatusT {
	t.Helper()
	states, err := handle.GetLatestStatus([]int64{jobID})
	require.NoError(t, err)
	st, ok := states[jobID]
	require.True(t, ok, "expected a status row for job %d", jobID)
	return st
}

// assertNoStatusRow verifies that a job has no status history at all.
func assertNoStatusRow(t *testing.T, handle *HandleT, jobID int64) {
	t.Helper()
	ds := handle.getDSList(false)
	var count int
	err := handle.DB().QueryRow(
		fmt.Sprintf("SELECT count(*) FROM %s WHERE job_id = $1", ds[len(ds)-1].JobStatusTable),
		jobID).Scan(&count)
	require.NoError(t, err)
	assert.Equal(t, 0, count, "job %d should have no status rows before first claim", jobID)
}

// failNTimes drives a job through n failing deliveries and returns its final state.
// Each iteration re-claims the job, completes it as failed, and waits out the
// backoff so it becomes claimable again.
func failNTimes(t *testing.T, handle *HandleT, jobID int64, n int, base time.Duration) {
	t.Helper()
	for i := 0; i < n; i++ {
		jobs := claimOne(t, handle, jobID)
		require.Len(t, jobs, 1, "attempt %d: job %d must be claimable", i+1, jobID)
		err := handle.CompleteJobs([]CompleteJobResult{{
			JobID: jobID, Attempt: jobs[0].LastJobStatus.AttemptNum,
			Succeeded: false, ErrorCode: "500", ErrorResponse: []byte(`{"error":"boom"}`),
		}})
		require.NoError(t, err)
		// Wait beyond the backoff window so the next claim sees retry_time in the
		// past. Tests use a short base to keep this fast.
		if i < n-1 {
			time.Sleep(base + 50*time.Millisecond)
		}
	}
}

// claimOne claims and asserts that the given job id is among the returned jobs,
// returning just that job's record. Other unrelated jobs may be claimed in the same
// batch, so this filters to the requested id.
func claimOne(t *testing.T, handle *HandleT, jobID int64) []*JobT {
	t.Helper()
	jobs, err := handle.Claim(nil, 50)
	require.NoError(t, err)
	for _, j := range jobs {
		if j.JobID == jobID {
			return []*JobT{j}
		}
	}
	require.Failf(t, "job not claimed", "expected job %d in claim batch, got %d jobs", jobID, len(jobs))
	return nil
}

// claimSingle asserts that exactly one job exists in the whole dataset and claims
// it. Use when the test owns the only job in its handle.
func claimSingle(t *testing.T, handle *HandleT) *JobT {
	t.Helper()
	jobs, err := handle.Claim(nil, 50)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	return jobs[0]
}

// ensure pq stays imported even when helper signatures change.
var _ = pq.Array
var _ = sql.ErrNoRows
