package jobsdb

import (
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"time"

	"github.com/lib/pq"
	"kassette.ai/kassette-server/utils/logger"
)

// Job lifecycle states. A job moves through these states (see JobStatusT.JobState):
//
//	(no row) -> waiting -> executing -> succeeded                     (happy path)
//	                   \            \-> waiting_retry -> executing ... (retryable failure)
//	                    \-------------------------------> failed       (exhausted retries, terminal)
//
// `succeeded` and `failed` are terminal states: a job in either state is never
// claimed again. `executing` is a transient lease state that is always held by at
// most one worker and is reclaimed on startup if the previous process died.
var (
	// ErrNoJobs is returned by Claim when no job is currently due for processing.
	ErrNoJobs = errors.New("jobsdb: no jobs available to claim")
)

// BackoffPolicy computes the time at which a failed job becomes eligible for its
// next attempt. The delay grows exponentially with the attempt number and is
// clamped to [Base, Max].
type BackoffPolicy struct {
	// Base is the delay applied after the first failure.
	Base time.Duration
	// Max caps the computed delay.
	Max time.Duration
}

// RetryTime returns the earliest instant at which the job may be retried after a
// failure recorded at failTime, given the 1-based number of the attempt that just
// failed. Attempt 1 fails -> Base, attempt 2 -> 2*Base, attempt 3 -> 4*Base, ...
func (b BackoffPolicy) RetryTime(failTime time.Time, failedAttempt int) time.Time {
	if b.Base <= 0 {
		return failTime
	}
	if failedAttempt < 1 {
		failedAttempt = 1
	}
	delay := b.Base
	// Double the base delay for every failure beyond the first.
	for i := 1; i < failedAttempt; i++ {
		delay *= 2
		if b.Max > 0 && delay >= b.Max {
			delay = b.Max
			break
		}
	}
	if b.Max > 0 && delay > b.Max {
		delay = b.Max
	}
	return failTime.Add(delay)
}

// backoff returns the configured backoff policy, falling back to sane defaults so
// that the lifecycle behaves correctly even when no configuration is provided.
func (jd *HandleT) backoff() BackoffPolicy {
	base := jd.retryBackoffBase
	max := jd.retryBackoffMax
	if base <= 0 {
		base = 10 * time.Second
	}
	if max <= 0 {
		max = 10 * time.Minute
	}
	if max < base {
		max = base
	}
	return BackoffPolicy{Base: base, Max: max}
}

// nowUTC returns the current instant in UTC. The status columns are
// TIMESTAMP WITHOUT TIME ZONE and the pq driver round-trips values as UTC, so all
// lifecycle writes and the retry_time comparison must use UTC to avoid a timezone
// skew that would otherwise make backoff windows appear hours in the future.
func nowUTC() time.Time {
	return time.Now().UTC()
}

// datasetLockKey derives a stable int64 advisory-lock key from a status-table name.
// FNV-1a is deterministic across processes, so every instance contending for the
// same dataset computes the same lock key without coordinating state.
func datasetLockKey(statusTable string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(statusTable))
	// Interpret the 64-bit hash as a signed int64, which pg_advisory_xact_lock takes.
	return int64(h.Sum64())
}

// MaxRetries returns the configured maximum number of delivery attempts for a job.
func (jd *HandleT) MaxRetries() int {
	if jd.maxRetryNumber <= 0 {
		return 1
	}
	return jd.maxRetryNumber
}

// isTerminalState reports whether the given state is a lifecycle terminal state.
func isTerminalState(state string) bool {
	return state == SucceededState || state == FailedState
}

// claimOneDS atomically claims up to limit due jobs from a single dataset and
// marks them `executing` inside one transaction. Rows are locked with
// FOR UPDATE SKIP LOCKED so concurrent workers never claim the same job, and the
// status insert happens in the same transaction as the lock acquisition, removing
// any window in which a job could be both executing and re-selected.
func (jd *HandleT) claimOneDS(ds dataSetT, customValFilters, sourceIDFilters []string, limit int, now time.Time) ([]*JobT, error) {
	if limit <= 0 {
		return nil, nil
	}

	txn, err := jd.dbHandle.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = txn.Rollback() }()

	// Serialize discovery of brand-new jobs per dataset. A job with no status row
	// cannot be protected by locking a status row, and a NOT EXISTS anti-join only
	// observes committed rows, so two transactions could otherwise both conclude the
	// job is unclaimed and insert duplicate executing leases. A transaction-scoped
	// advisory lock (released automatically on commit/rollback) makes the
	// read-then-insert for new jobs atomic per dataset. Existing-job claims below
	// still use row-level SKIP LOCKED, so retries across many workers stay concurrent.
	if _, err := txn.Exec("SELECT pg_advisory_xact_lock($1)", datasetLockKey(ds.JobStatusTable)); err != nil {
		return nil, err
	}

	// latest: the most recent status row (by id) for every job that has one.
	// eligible: jobs whose latest state allows another attempt right now:
	//   - jobs with no status row at all (brand new, implicitly waiting), or
	//   - waiting / waiting_retry / failed-but-not-exhausted jobs whose retry_time
	//     has passed and whose attempt count is below the configured maximum.
	// Terminal (succeeded / failed-exhausted) and currently executing jobs are
	// excluded so they can never be claimed twice.
	//
	// The custom-val / source filters are applied here so that they constrain both
	// the lock and the insert. Both the existing-job and new-job queries alias the
	// jobs table as "j", so the predicates are expressed against that alias.
	customFilter := ""
	if len(customValFilters) > 0 {
		customFilter = " AND " + jd.constructQuery("j.custom_val", customValFilters, "OR")
	}
	sourceFilter := ""
	if len(sourceIDFilters) > 0 {
		sourceFilter = " AND " + jd.constructJSONQuery("j.parameters", "source_id", sourceIDFilters, "OR")
	}

	// Phase 1: lock the due jobs that already have a status row. Locking the
	// physical status table (not a CTE) is required for FOR UPDATE in Postgres.
	lockExistingSQL := fmt.Sprintf(`
		WITH latest AS (
			SELECT s.job_id, s.id AS sid, s.job_state, s.attempt, s.retry_time
			FROM %[1]s s
			WHERE s.id IN (SELECT MAX(id) FROM %[1]s GROUP BY job_id)
		),
		eligible AS (
			SELECT j.job_id
			FROM %[2]s j
			JOIN latest l ON l.job_id = j.job_id
			WHERE l.job_state IN ('%[3]s', '%[4]s', '%[5]s')
			  AND COALESCE(l.retry_time, $1) <= $1
			  AND l.attempt < %[6]d
			  %[7]s %[8]s
		)
		SELECT s.job_id, s.attempt
		FROM %[1]s s
		JOIN latest l ON l.sid = s.id
		JOIN eligible e ON e.job_id = s.job_id
		ORDER BY s.job_id
		LIMIT %[9]d
		FOR UPDATE OF s SKIP LOCKED`,
		ds.JobStatusTable, ds.JobTable,
		WaitingState, WaitingRetryState, FailedState,
		jd.MaxRetries(), customFilter, sourceFilter, limit)

	lockedRows, err := txn.Query(lockExistingSQL, now)
	if err != nil {
		return nil, err
	}
	type lockedJob struct {
		jobID   int64
		attempt int
	}
	lockedIDs := make([]int64, 0)
	// priorAttempt maps job id to the attempt on its previously-latest status row.
	// The row is locked FOR UPDATE, so reading the attempt here is consistent with
	// the lease we are about to insert.
	priorAttempt := map[int64]int{}
	for lockedRows.Next() {
		var lj lockedJob
		if err := lockedRows.Scan(&lj.jobID, &lj.attempt); err != nil {
			_ = lockedRows.Close()
			return nil, err
		}
		lockedIDs = append(lockedIDs, lj.jobID)
		priorAttempt[lj.jobID] = lj.attempt
	}
	_ = lockedRows.Close()
	if err := lockedRows.Err(); err != nil {
		return nil, err
	}

	// Phase 2: lock brand-new jobs that have no status row yet. Locking the job
	// row itself serializes two workers discovering the same unprocessed job.
	remaining := limit - len(lockedIDs)
	var newJobIDs []int64
	if remaining > 0 {
		lockNewSQL := fmt.Sprintf(`
			SELECT j.job_id
			FROM %[1]s j
			WHERE NOT EXISTS (SELECT 1 FROM %[2]s s WHERE s.job_id = j.job_id)
			  %[3]s %[4]s
			ORDER BY j.job_id
			LIMIT %[5]d
			FOR UPDATE OF j SKIP LOCKED`,
			ds.JobTable, ds.JobStatusTable, customFilter, sourceFilter, remaining)
		newRows, err := txn.Query(lockNewSQL)
		if err != nil {
			return nil, err
		}
		for newRows.Next() {
			var id int64
			if err := newRows.Scan(&id); err != nil {
				_ = newRows.Close()
				return nil, err
			}
			newJobIDs = append(newJobIDs, id)
		}
		_ = newRows.Close()
		if err := newRows.Err(); err != nil {
			return nil, err
		}
	}

	allJobIDs := append(append([]int64{}, lockedIDs...), newJobIDs...)
	if len(allJobIDs) == 0 {
		// Nothing to claim; committing releases any locks acquired.
		return nil, txn.Commit()
	}

	// Phase 3: insert the executing lease rows in the same transaction. The
	// insert is what makes the claim durable: once committed, the job's latest
	// state is executing and every other claimant skips it.
	insertStmt, err := txn.Prepare(pq.CopyIn(ds.JobStatusTable,
		"job_id", "job_state", "attempt", "exec_time", "retry_time", "error_code", "error_response"))
	if err != nil {
		return nil, err
	}
	for _, id := range allJobIDs {
		nextAttempt := priorAttempt[id] + 1
		if _, err := insertStmt.Exec(id, ExecutingState, nextAttempt, now, now, "", "{}"); err != nil {
			_ = insertStmt.Close()
			return nil, err
		}
	}
	if _, err := insertStmt.Exec(); err != nil {
		_ = insertStmt.Close()
		return nil, err
	}
	if err := insertStmt.Close(); err != nil {
		return nil, err
	}

	if err := txn.Commit(); err != nil {
		return nil, err
	}

	// Phase 5: load the full job payloads for the claimed jobs after commit. The
	// claim (lock + state transition) is already durable, so this read cannot hand
	// the same job to another worker.
	return jd.loadJobsByID(ds, allJobIDs)
}

// loadJobsByID returns the full job records (with latest status) for the given ids.
func (jd *HandleT) loadJobsByID(ds dataSetT, jobIDs []int64) ([]*JobT, error) {
	if len(jobIDs) == 0 {
		return nil, nil
	}
	sqlStatement := fmt.Sprintf(`
		SELECT %[1]s.job_id, %[1]s.uuid, %[1]s.parameters, %[1]s.custom_val, %[1]s.event_payload,
		       %[1]s.created_at, %[1]s.expire_at,
		       l.job_state, l.attempt, l.exec_time, l.retry_time, l.error_code, l.error_response
		FROM %[1]s
		JOIN (
			SELECT job_id, job_state, attempt, exec_time, retry_time, error_code, error_response
			FROM %[2]s
			WHERE id IN (SELECT MAX(id) FROM %[2]s GROUP BY job_id)
		) l ON l.job_id = %[1]s.job_id
		WHERE %[1]s.job_id = ANY($1)
		ORDER BY %[1]s.job_id`, ds.JobTable, ds.JobStatusTable)

	rows, err := jd.dbHandle.Query(sqlStatement, pq.Array(jobIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*JobT, 0, len(jobIDs))
	for rows.Next() {
		var job JobT
		if err := rows.Scan(&job.JobID, &job.UUID, &job.Parameters, &job.CustomVal,
			&job.EventPayload, &job.CreatedAt, &job.ExpireAt,
			&job.LastJobStatus.JobState, &job.LastJobStatus.AttemptNum,
			&job.LastJobStatus.ExecTime, &job.LastJobStatus.RetryTime,
			&job.LastJobStatus.ErrorCode, &job.LastJobStatus.ErrorResponse); err != nil {
			return nil, err
		}
		out = append(out, &job)
	}
	return out, rows.Err()
}

// Claim atomically selects up to limit due jobs and leases them to the caller by
// moving them into the executing state. It is safe to call concurrently from many
// worker goroutines: Postgres row locks (FOR UPDATE SKIP LOCKED) guarantee each
// job is handed to exactly one worker, and the state transition is committed in the
// same transaction that takes the lock, so there is no window in which a job is
// marked executing but still selectable.
//
// A job is due when it is either brand new (no status row) or its latest state is
// waiting/waiting_retry/non-exhausted-failed and its retry_time has passed. Jobs
// that are executing or in a terminal state are never returned.
func (jd *HandleT) Claim(customValFilters []string, limit int, sourceIDFilters ...string) ([]*JobT, error) {
	jd.dsMigrationLock.RLock()
	defer jd.dsMigrationLock.RUnlock()

	dsList := jd.getDSList(false)
	out := make([]*JobT, 0)
	if limit <= 0 || len(dsList) == 0 {
		return out, nil
	}

	remaining := limit
	for _, ds := range dsList {
		if remaining <= 0 {
			break
		}
		jobs, err := jd.claimOneDS(ds, customValFilters, sourceIDFilters, remaining, nowUTC())
		if err != nil {
			logger.Error(fmt.Sprintf("Claim failed on dataset %s: %v", ds.JobTable, err))
			continue
		}
		out = append(out, jobs...)
		remaining = limit - len(out)
	}
	return out, nil
}

// CompleteJobResult describes the terminal outcome of processing one claimed job.
type CompleteJobResult struct {
	// JobID identifies the job that was processed.
	JobID int64
	// Attempt is the attempt number that just ran (the attempt on the executing row).
	Attempt int
	// Succeeded is true when the destination accepted the job.
	Succeeded bool
	// ErrorCode / ErrorResponse record the failure detail (ignored on success).
	ErrorCode     string
	ErrorResponse []byte
}

// CompleteJobs records the outcome of a batch of previously claimed jobs, applying
// the lifecycle state machine and backoff in a single status-table append per job:
//
//   - success            -> succeeded (terminal)
//   - failure, retries left -> waiting_retry with retry_time = now + backoff(attempt)
//   - failure, exhausted   -> failed (terminal), never claimed again
//
// The appended row becomes the job's latest status, which is exactly what Claim and
// the recovery path consult. Appending (rather than mutating) preserves the full
// attempt history for debugging/health reporting.
func (jd *HandleT) CompleteJobs(results []CompleteJobResult) error {
	if len(results) == 0 {
		return nil
	}

	jd.dsMigrationLock.RLock()
	defer jd.dsMigrationLock.RUnlock()

	dsList := jd.getDSList(false)
	if len(dsList) == 0 {
		return fmt.Errorf("jobsdb: no datasets available to complete jobs")
	}
	now := nowUTC()
	policy := jd.backoff()
	ranges := jd.getDSRangeList(true)

	// Group the results by the dataset that owns each job, so the status row is
	// always appended to the same dataset the job (and its claim) lives in. Writing
	// a completion to the wrong status table would make it invisible to Claim.
	byDS := map[string][]CompleteJobResult{}
	order := make([]string, 0)
	for _, r := range results {
		ds := jd.datasetForJob(r.JobID, dsList, ranges)
		key := ds.JobStatusTable
		if _, seen := byDS[key]; !seen {
			order = append(order, key)
		}
		byDS[key] = append(byDS[key], r)
	}

	for _, key := range order {
		ds := datasetByStatusTable(dsList, key)
		if err := jd.completeJobsInDS(ds, byDS[key], now, policy); err != nil {
			return err
		}
	}
	return nil
}

// datasetForJob resolves the dataset owning a job id. Closed ranges cover every
// dataset except the actively-written last one, which owns any id beyond the
// largest closed-range maximum.
func (jd *HandleT) datasetForJob(jobID int64, dsList []dataSetT, ranges []dataSetRangeT) dataSetT {
	for _, r := range ranges {
		if jobID >= r.minJobID && jobID <= r.maxJobID {
			return r.ds
		}
	}
	return dsList[len(dsList)-1]
}

func datasetByStatusTable(dsList []dataSetT, statusTable string) dataSetT {
	for _, ds := range dsList {
		if ds.JobStatusTable == statusTable {
			return ds
		}
	}
	return dsList[len(dsList)-1]
}

// completeJobsInDS appends the lifecycle outcome rows for one dataset in a single
// transaction.
func (jd *HandleT) completeJobsInDS(ds dataSetT, results []CompleteJobResult, now time.Time, policy BackoffPolicy) error {
	txn, err := jd.dbHandle.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = txn.Rollback() }()

	stmt, err := txn.Prepare(pq.CopyIn(ds.JobStatusTable,
		"job_id", "job_state", "attempt", "exec_time", "retry_time", "error_code", "error_response"))
	if err != nil {
		return err
	}

	for _, r := range results {
		attempt := r.Attempt
		if attempt < 1 {
			attempt = 1
		}
		state := SucceededState
		retryTime := now
		errorCode := ""
		errorResp := []byte("{}")

		if !r.Succeeded {
			errorCode = r.ErrorCode
			if len(r.ErrorResponse) > 0 {
				errorResp = r.ErrorResponse
			}
			if attempt >= jd.MaxRetries() {
				// Retry budget exhausted: terminal failure.
				state = FailedState
				retryTime = now
			} else {
				state = WaitingRetryState
				retryTime = policy.RetryTime(now, attempt)
			}
		}

		if _, err := stmt.Exec(r.JobID, state, attempt, now, retryTime, errorCode, string(errorResp)); err != nil {
			_ = stmt.Close()
			return err
		}
	}

	if _, err := stmt.Exec(); err != nil {
		_ = stmt.Close()
		return err
	}
	if err := stmt.Close(); err != nil {
		return err
	}
	return txn.Commit()
}

// ReclaimExecuting moves every job left in the executing state by a previous
// process back to a retryable state. It runs once at startup. A job that still has
// retry budget goes to waiting_retry and is immediately eligible (retry_time in
// the past); a job whose attempts are exhausted goes to the terminal failed state.
//
// Crucially this appends a new status row rather than deleting the executing row,
// so the attempt history and count are preserved across the restart and the job is
// retried at most its configured number of times - never silently dropped and
// never retried without limit.
func (jd *HandleT) ReclaimExecuting() error {
	jd.dsMigrationLock.Lock()
	defer jd.dsMigrationLock.Unlock()

	dsList := jd.getDSList(false)
	now := nowUTC()
	var firstErr error
	for _, ds := range dsList {
		if err := jd.reclaimExecutingDS(ds, now); err != nil {
			logger.Error(fmt.Sprintf("ReclaimExecuting failed for %s: %v", ds.JobStatusTable, err))
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func (jd *HandleT) reclaimExecutingDS(ds dataSetT, now time.Time) error {
	// Snapshot the latest status row of every job that is currently executing.
	rows, err := jd.dbHandle.Query(fmt.Sprintf(`
		SELECT s.job_id, s.attempt
		FROM %[1]s s
		WHERE s.id IN (SELECT MAX(id) FROM %[1]s GROUP BY job_id)
		  AND s.job_state = '%[2]s'`, ds.JobStatusTable, ExecutingState))
	if err != nil {
		return err
	}
	type orphan struct {
		jobID   int64
		attempt int
	}
	orphans := make([]orphan, 0)
	for rows.Next() {
		var o orphan
		if err := rows.Scan(&o.jobID, &o.attempt); err != nil {
			_ = rows.Close()
			return err
		}
		orphans = append(orphans, o)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(orphans) == 0 {
		return nil
	}

	txn, err := jd.dbHandle.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = txn.Rollback() }()

	stmt, err := txn.Prepare(pq.CopyIn(ds.JobStatusTable,
		"job_id", "job_state", "attempt", "exec_time", "retry_time", "error_code", "error_response"))
	if err != nil {
		return err
	}
	// A reclaimed job is immediately due: retry_time is set in the past.
	reclaimDue := now.Add(-time.Second)
	for _, o := range orphans {
		attempt := o.attempt
		if attempt < 1 {
			attempt = 1
		}
		state := WaitingRetryState
		if attempt >= jd.MaxRetries() {
			state = FailedState
		}
		if _, err := stmt.Exec(o.jobID, state, attempt, now, reclaimDue, "",
			`{"reclaimed":"process restarted while job was executing"}`); err != nil {
			_ = stmt.Close()
			return err
		}
	}
	if _, err := stmt.Exec(); err != nil {
		_ = stmt.Close()
		return err
	}
	if err := stmt.Close(); err != nil {
		return err
	}
	return txn.Commit()
}

// GetLatestStatus returns the most recent status row for each of the given job ids.
// Useful for asserting lifecycle state in tests and for health reporting.
func (jd *HandleT) GetLatestStatus(jobIDs []int64) (map[int64]*JobStatusT, error) {
	result := map[int64]*JobStatusT{}
	if len(jobIDs) == 0 {
		return result, nil
	}
	jd.dsMigrationLock.RLock()
	defer jd.dsMigrationLock.RUnlock()

	dsList := jd.getDSList(false)
	for _, ds := range dsList {
		rows, err := jd.dbHandle.Query(fmt.Sprintf(`
			SELECT s.job_id, s.job_state, s.attempt, s.exec_time, s.retry_time,
			       COALESCE(s.error_code, ''), COALESCE(s.error_response, '{}'::jsonb)
			FROM %[1]s s
			WHERE s.id IN (SELECT MAX(id) FROM %[1]s GROUP BY job_id)
			  AND s.job_id = ANY($1)`, ds.JobStatusTable), pq.Array(jobIDs))
		if err != nil {
			return result, err
		}
		for rows.Next() {
			var st JobStatusT
			if err := rows.Scan(&st.JobID, &st.JobState, &st.AttemptNum, &st.ExecTime,
				&st.RetryTime, &st.ErrorCode, &st.ErrorResponse); err != nil {
				_ = rows.Close()
				return result, err
			}
			result[st.JobID] = &st
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return result, err
		}
	}
	return result, nil
}

// DB exposes the underlying connection for test setup/teardown only. Production
// code must go through the lifecycle methods.
func (jd *HandleT) DB() *sql.DB { return jd.dbHandle }
