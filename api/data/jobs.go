package data

import (
	"database/sql"
	"errors"

	"github.com/alfg/openencoder/api/types"
	"github.com/lib/pq"
)

// Jobs represents the Jobs database operations.
type Jobs interface {
	GetJobs(offset, count int) *[]types.Job
	GetJobByID(id int64) (*types.Job, error)
	GetJobByGUID(id string) (*types.Job, error)
	GetJobStatusByID(id int64) (string, error)
	GetJobStatusByGUID(guid string) (string, error)
	GetJobsCount() int
	GetJobsStats() (*[]Stats, error)
	CreateJob(job types.Job) *types.Job
	CreateEncode(ed types.Encode) *types.Encode
	UpdateEncodeProbeByID(id int64, jsonString string) error
	UpdateEncodeOptionsByID(id int64, options string) error
	UpdateTransferProgressByID(id int64, progress float64) error
	UpdateEncodeProgressByID(id int64, progress float64, speed string, fps float64) error
	UpdateJobByID(id int, job types.Job) *types.Job
	UpdateJobStatusByID(id int, status string) error
	UpdateJobStatusByGUID(guid string, status string) error

	// Reliable cancel/restart state transitions with generation fencing.
	CancelJobIfLive(id int64) (generation int64, changed bool, err error)
	BeginRestart(id int64) (prevStatus string, newGeneration int64, err error)
	RollbackRestartStatus(id int64, prevStatus string) error
	TransitionJobStatusFenced(guid string, generation int64, to string, from ...string) (applied bool, err error)
	WriteEncodeProgressFenced(guid string, generation int64, progress float64, speed string, fps float64) (applied bool, err error)
	WriteTransferProgressFenced(guid string, generation int64, progress float64) (applied bool, err error)
	JobExecutionAlive(guid string, generation int64) (alive bool, err error)
}

// JobsOp represents a job operation.
type JobsOp struct{}

var _ Jobs = &JobsOp{}

// jobSelect is the canonical jobs+encode join used by every read so the
// sqlx aliased columns map onto types.Job/Encode.
const jobSelect = `
  SELECT
        jobs.*,
        encode.id "encode.id",
        encode.probe "encode.probe",
        encode.options "encode.options",
        encode.progress "encode.progress",
        encode.speed "encode.speed",
        encode.fps "encode.fps"
  FROM jobs
  LEFT JOIN encode ON jobs.id = encode.job_id`

// Stats struct for displaying status and count of a job.
type Stats struct {
	Status string `db:"status" json:"status"`
	Count  int    `db:"count" json:"count"`
}

// GetJobs Gets all jobs.
func (j JobsOp) GetJobs(offset, count int) *[]types.Job {
	query := jobSelect + ` ORDER BY id DESC LIMIT $1 OFFSET $2`

	db, err := ConnectDB()
	if err != nil {
		return &[]types.Job{}
	}
	defer db.Close()

	jobs := []types.Job{}
	if err := db.Select(&jobs, query, count, offset); err != nil {
		log.Warn(err)
	}
	return &jobs
}

// GetJobByID Gets a job by ID.
func (j JobsOp) GetJobByID(id int64) (*types.Job, error) {
	query := jobSelect + ` WHERE jobs.id = $1`

	db, err := ConnectDB()
	if err != nil {
		return &types.Job{}, err
	}
	defer db.Close()

	job := types.Job{}
	if err := db.Get(&job, query, id); err != nil {
		log.Warn(err)
		return &job, err
	}
	return &job, nil
}

// GetJobByGUID Gets a job by GUID.
func (j JobsOp) GetJobByGUID(guid string) (*types.Job, error) {
	query := jobSelect + ` WHERE jobs.guid = $1`

	db, err := ConnectDB()
	if err != nil {
		return &types.Job{}, err
	}
	defer db.Close()

	job := types.Job{}
	if err := db.Get(&job, query, guid); err != nil {
		log.Warn(err)
		return &job, err
	}
	return &job, nil
}

// GetJobStatusByID Gets a job status by ID.
func (j JobsOp) GetJobStatusByID(id int64) (string, error) {
	var status string
	const query = `SELECT status FROM jobs WHERE id = $1`

	db, err := ConnectDB()
	if err != nil {
		return "", err
	}
	defer db.Close()

	if err := db.Get(&status, query, id); err != nil {
		log.Error(err)
		return status, err
	}
	return status, nil
}

// GetJobStatusByGUID Gets a job status by GUID.
func (j JobsOp) GetJobStatusByGUID(guid string) (string, error) {
	var status string
	const query = `SELECT status FROM jobs WHERE guid = $1`

	db, err := ConnectDB()
	if err != nil {
		return "", err
	}
	defer db.Close()

	if err := db.Get(&status, query, guid); err != nil {
		log.Error(err)
		return status, err
	}
	return status, nil
}

// GetJobsCount Gets a count of all jobs.
func (j JobsOp) GetJobsCount() int {
	var count int
	const query = `SELECT COUNT(*) FROM jobs`

	db, err := ConnectDB()
	if err != nil {
		return 0
	}
	defer db.Close()

	if err := db.Get(&count, query); err != nil {
		log.Error(err)
	}
	return count
}

// GetJobsStats Gets a count of each status.
func (j JobsOp) GetJobsStats() (*[]Stats, error) {
	const query = `SELECT status, count(status) FROM jobs GROUP BY status`

	db, err := ConnectDB()
	if err != nil {
		return &[]Stats{}, err
	}
	defer db.Close()

	s := []Stats{}
	if err := db.Select(&s, query); err != nil {
		log.Error(err)
		return &s, err
	}

	// Fill every known status so the dashboard always renders all rows.
	byStatus := map[string]int{}
	for _, st := range s {
		byStatus[st.Status] = st.Count
	}
	resp := make([]Stats, 0, len(types.JobStatuses))
	for _, status := range types.JobStatuses {
		resp = append(resp, Stats{Status: status, Count: byStatus[status]})
	}
	return &resp, nil
}

// CreateJob creates a job in database. New jobs always start generation 1.
func (j JobsOp) CreateJob(job types.Job) *types.Job {
	const query = `
      INSERT INTO
        jobs (guid,preset,status,source,destination,generation)
      VALUES (:guid,:preset,:status,:source,:destination,1)
      RETURNING id`

	db, err := ConnectDB()
	if err != nil {
		log.Error(err)
		return &job
	}
	defer db.Close()

	tx := db.MustBegin()
	stmt, err := tx.PrepareNamed(query)
	if err != nil {
		log.Error(err.Error())
		_ = tx.Rollback()
		return &job
	}
	defer stmt.Close()

	var id int64
	if err := stmt.QueryRowx(&job).Scan(&id); err != nil {
		log.Error(err.Error())
		_ = tx.Rollback()
		return &job
	}
	if err := tx.Commit(); err != nil {
		log.Error(err.Error())
		return &job
	}

	job.ID = id
	job.Generation = 1
	return &job
}

// CreateEncode creates encode in database.
func (j JobsOp) CreateEncode(ed types.Encode) *types.Encode {
	const query = `
      INSERT INTO
        encode (probe,options,progress,job_id)
      VALUES (:probe,:options,:progress,:job_id)
      RETURNING id`

	db, err := ConnectDB()
	if err != nil {
		log.Error(err)
		return &ed
	}
	defer db.Close()

	tx := db.MustBegin()
	stmt, err := tx.PrepareNamed(query)
	if err != nil {
		log.Error(err.Error())
		_ = tx.Rollback()
		return &ed
	}
	defer stmt.Close()

	var id int64
	if err := stmt.QueryRowx(&ed).Scan(&id); err != nil {
		log.Error(err.Error())
		_ = tx.Rollback()
		return &ed
	}
	if err := tx.Commit(); err != nil {
		log.Error(err.Error())
		return &ed
	}

	ed.EncodeID = id
	return &ed
}

// UpdateEncodeProbeByID Update encode probe by ID.
func (j JobsOp) UpdateEncodeProbeByID(id int64, jsonString string) error {
	const query = `UPDATE encode SET probe = $1 WHERE id = $2`

	db, err := ConnectDB()
	if err != nil {
		return err
	}
	defer db.Close()

	_, err = db.Exec(query, jsonString, id)
	if err != nil {
		log.Error(err)
	}
	return err
}

// UpdateEncodeOptionsByID Update encode options by ID.
func (j JobsOp) UpdateEncodeOptionsByID(id int64, options string) error {
	const query = `UPDATE encode SET options = $1 WHERE id = $2`

	db, err := ConnectDB()
	if err != nil {
		return err
	}
	defer db.Close()

	_, err = db.Exec(query, options, id)
	if err != nil {
		log.Error(err)
	}
	return err
}

// UpdateTransferProgressByID Update progress by ID (legacy ungated write).
func (j JobsOp) UpdateTransferProgressByID(id int64, progress float64) error {
	const query = `UPDATE encode SET progress = $1 WHERE id = $2`

	db, err := ConnectDB()
	if err != nil {
		return err
	}
	defer db.Close()

	_, err = db.Exec(query, progress, id)
	if err != nil {
		log.Error(err)
	}
	return err
}

// UpdateEncodeProgressByID Update progress, speed, and fps by ID (legacy
// ungated write). The worker progress path uses the fenced variant.
func (j JobsOp) UpdateEncodeProgressByID(id int64, progress float64, speed string, fps float64) error {
	const query = `
        UPDATE encode
        SET progress = $1, speed = $2, fps = $3
        WHERE id = $4`

	db, err := ConnectDB()
	if err != nil {
		return err
	}
	defer db.Close()

	_, err = db.Exec(query, progress, speed, fps, id)
	if err != nil {
		log.Error(err)
	}
	return err
}

// UpdateJobByID Update job by ID.
func (j JobsOp) UpdateJobByID(id int, job types.Job) *types.Job {
	const query = `UPDATE jobs SET status = :status WHERE id = :id`

	db, err := ConnectDB()
	if err != nil {
		return &job
	}
	defer db.Close()

	if _, err := db.NamedExec(query, &job); err != nil {
		log.Error(err)
	}
	return &job
}

// UpdateJobStatusByID Update job by ID.
func (j JobsOp) UpdateJobStatusByID(id int, status string) error {
	const query = `UPDATE jobs SET status = $1 WHERE id = $2`

	db, err := ConnectDB()
	if err != nil {
		return err
	}
	defer db.Close()

	_, err = db.Exec(query, status, id)
	if err != nil {
		log.Error(err)
	}
	return err
}

// UpdateJobStatusByGUID Update job status by GUID.
func (j JobsOp) UpdateJobStatusByGUID(guid string, status string) error {
	const query = `UPDATE jobs SET status = $1 WHERE guid = $2`

	db, err := ConnectDB()
	if err != nil {
		return err
	}
	defer db.Close()

	_, err = db.Exec(query, status, guid)
	if err != nil {
		log.Error(err)
	}
	return err
}

// CancelJobIfLive atomically moves the job to cancelled only while its
// current status is in the shared LiveJobStatuses set. The conditional
// UPDATE is the database-boundary enforcement of the cancel rule: a
// concurrent restart or terminal write cannot be overwritten. It returns
// the row's generation and changed=false when no row matched.
func (j JobsOp) CancelJobIfLive(id int64) (int64, bool, error) {
	const query = `
      UPDATE jobs
      SET status = $1
      WHERE id = $2 AND status = ANY($3)
      RETURNING generation`

	db, err := ConnectDB()
	if err != nil {
		return 0, false, err
	}
	defer db.Close()

	var generation int64
	err = db.QueryRowx(query, types.JobCancelled, id, pq.Array(types.LiveJobStatuses)).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		log.Error(err)
		return 0, false, err
	}
	return generation, true, nil
}

// BeginRestart performs the restart transition in one transaction:
//   - lock the job row and re-check it is cancelled/error (the shared
//     restart rule, enforced at the database boundary);
//   - increment generation, which immediately fences every write of the
//     previous execution;
//   - reset progress/speed/fps to their initial values (progress 0,
//     speed NULL, fps 0);
//   - set status=restarting while the new queue message is being delivered;
//     the worker's first fenced transition moves it into downloading.
//
// It returns the previous status and the new generation. When the row is no
// longer restartable it returns types.ErrRestartStateChanged.
func (j JobsOp) BeginRestart(id int64) (string, int64, error) {
	db, err := ConnectDB()
	if err != nil {
		return "", 0, err
	}
	defer db.Close()

	tx, err := db.Beginx()
	if err != nil {
		return "", 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var prevStatus string
	if err := tx.QueryRowx(
		`SELECT status FROM jobs WHERE id = $1 FOR UPDATE`, id,
	).Scan(&prevStatus); err != nil {
		return "", 0, err
	}
	if !containsString(types.RestartableJobStatuses, prevStatus) {
		return prevStatus, 0, types.ErrRestartStateChanged
	}

	var newGeneration int64
	if err := tx.QueryRowx(
		`UPDATE jobs
         SET generation = generation + 1, status = $1
         WHERE id = $2
         RETURNING generation`,
		types.JobRestarting, id,
	).Scan(&newGeneration); err != nil {
		return prevStatus, 0, err
	}

	// Reset the encode counters to the initial state of a freshly created
	// job so the progress bar never continues from the old attempt.
	if _, err := tx.Exec(
		`UPDATE encode SET progress = 0, speed = NULL, fps = 0 WHERE job_id = $1`,
		id,
	); err != nil {
		return prevStatus, 0, err
	}

	if err := tx.Commit(); err != nil {
		return prevStatus, 0, err
	}
	committed = true
	return prevStatus, newGeneration, nil
}

// RollbackRestartStatus restores the previous terminal status when queue
// delivery failed after BeginRestart. The generation bump is intentionally
// kept: it still fences any stale execution, and the next restart bumps
// again.
func (j JobsOp) RollbackRestartStatus(id int64, prevStatus string) error {
	const query = `UPDATE jobs SET status = $1 WHERE id = $2`

	db, err := ConnectDB()
	if err != nil {
		return err
	}
	defer db.Close()

	_, err = db.Exec(query, prevStatus, id)
	if err != nil {
		log.Error(err)
	}
	return err
}

// TransitionJobStatusFenced applies a worker stage transition only when the
// message generation still matches the row and the current status is in
// from (default: the live set). A zero rows-affected result means the
// execution was cancelled or superseded and must stop writing.
func (j JobsOp) TransitionJobStatusFenced(guid string, generation int64, to string, from ...string) (bool, error) {
	if len(from) == 0 {
		from = types.LiveJobStatuses
	}
	const query = `
      UPDATE jobs
      SET status = $1
      WHERE guid = $2 AND generation = $3 AND status = ANY($4)`

	db, err := ConnectDB()
	if err != nil {
		return false, err
	}
	defer db.Close()

	res, err := db.Exec(query, to, guid, generation, pq.Array(from))
	if err != nil {
		log.Error(err)
		return false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// WriteEncodeProgressFenced updates progress/speed/fps only for the
// matching generation and while the job remains live. This is the write
// path that guarantees a cancelled or superseded execution cannot leave new
// progress behind.
func (j JobsOp) WriteEncodeProgressFenced(guid string, generation int64, progress float64, speed string, fps float64) (bool, error) {
	const query = `
      UPDATE encode e
      SET progress = $3, speed = $4, fps = $5
      FROM jobs j
      WHERE e.job_id = j.id
        AND j.guid = $1
        AND j.generation = $2
        AND j.status = ANY($6)`

	db, err := ConnectDB()
	if err != nil {
		return false, err
	}
	defer db.Close()

	res, err := db.Exec(query, guid, generation, progress, speed, fps, pq.Array(types.LiveJobStatuses))
	if err != nil {
		log.Error(err)
		return false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// WriteTransferProgressFenced updates only the progress column (download/
// upload completion) under the same generation/status fence.
func (j JobsOp) WriteTransferProgressFenced(guid string, generation int64, progress float64) (bool, error) {
	const query = `
      UPDATE encode e
      SET progress = $3
      FROM jobs j
      WHERE e.job_id = j.id
        AND j.guid = $1
        AND j.generation = $2
        AND j.status = ANY($4)`

	db, err := ConnectDB()
	if err != nil {
		return false, err
	}
	defer db.Close()

	res, err := db.Exec(query, guid, generation, progress, pq.Array(types.LiveJobStatuses))
	if err != nil {
		log.Error(err)
		return false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// JobExecutionAlive reports whether the given generation still owns a live
// job. The worker progress loop polls this as the cross-process cancel /
// restart fence.
func (j JobsOp) JobExecutionAlive(guid string, generation int64) (bool, error) {
	const query = `
      SELECT EXISTS(
        SELECT 1 FROM jobs
        WHERE guid = $1 AND generation = $2 AND status = ANY($3)
      )`

	db, err := ConnectDB()
	if err != nil {
		return false, err
	}
	defer db.Close()

	var alive bool
	if err := db.Get(&alive, query, guid, generation, pq.Array(types.LiveJobStatuses)); err != nil {
		log.Error(err)
		return false, err
	}
	return alive, nil
}

func containsString(set []string, want string) bool {
	for _, s := range set {
		if s == want {
			return true
		}
	}
	return false
}
