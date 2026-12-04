package server

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"sync"

	"github.com/alfg/openencoder/api/config"
	"github.com/alfg/openencoder/api/data"
	"github.com/alfg/openencoder/api/jobflow"
	"github.com/alfg/openencoder/api/types"
	"github.com/gin-gonic/gin"
	"github.com/gocraft/work"
	"github.com/rs/xid"
)

type request struct {
	Preset      string `json:"preset" binding:"required"`
	Source      string `json:"source" binding:"required"`
	Destination string `json:"dest" binding:"required"`
}

type updateRequest struct {
	Status string `json:"status"`
}

type response struct {
	Message string     `json:"message"`
	Status  int        `json:"status"`
	Job     *types.Job `json:"job"`
}

// workQueue adapts the package-level gocraft/work enqueuer (initialized by
// NewServer and swapped by tests) to the jobflow.Queue interface. Reading the
// global at call time keeps test seam replacement effective.
type workQueue struct{}

func (workQueue) Enqueue(jobName string, args map[string]interface{}) error {
	if enqueuer == nil {
		return errors.New("work queue enqueuer is not initialized")
	}
	_, err := enqueuer.Enqueue(jobName, work.Q(args))
	return err
}

// newJobFlowService builds the shared cancel/restart service over the real
// data repository and queue. The process-wide registry is shared with the
// worker entry so co-located server+worker deployments get deterministic
// same-process drain ordering; the generation fence is the cross-process
// guarantee.
func newJobFlowService() *jobflow.Service {
	return jobflow.NewService(
		data.New().Jobs,
		workQueue{},
		config.Get().WorkerJobName,
		jobflow.DefaultRegistry,
	)
}

// writeJobFlowError maps the shared state-machine errors to the HTTP
// response contract: stable HTTP status plus machine-readable error_code.
func writeJobFlowError(c *gin.Context, err error) {
	var conflict *jobflow.ConflictError
	if errors.As(err, &conflict) {
		c.JSON(conflict.HTTPStatus, gin.H{
			"status":         conflict.HTTPStatus,
			"message":        conflict.Message,
			"error":          conflict.Message,
			"error_code":     conflict.Code,
			"current_status": conflict.CurrentStatus,
		})
		return
	}
	var enqueueErr *jobflow.EnqueueError
	if errors.As(err, &enqueueErr) {
		c.JSON(http.StatusBadGateway, gin.H{
			"status":     http.StatusBadGateway,
			"message":    enqueueErr.Error(),
			"error":      enqueueErr.Error(),
			"error_code": jobflow.CodeEnqueueFailed,
		})
		return
	}
	log.Error(err)
	c.JSON(http.StatusInternalServerError, gin.H{
		"status":     http.StatusInternalServerError,
		"error":      err.Error(),
		"error_code": "JOB_INTERNAL_ERROR",
	})
}

func createJobHandler(c *gin.Context) {
	user, _ := c.Get(JwtIdentityKey)

	// Role check.
	if !isAdminOrOperator(user) {
		c.JSON(http.StatusUnauthorized, gin.H{"message": "unauthorized"})
		return
	}

	// Decode json.
	var json request
	if err := c.ShouldBindJSON(&json); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Create Job row first in the queued state (generation 1). The queue
	// delivery below carries the same generation; if delivery fails the row
	// is parked in error instead of being left looking queued with no
	// message (see A6).
	job := types.Job{
		GUID:        xid.New().String(),
		Preset:      json.Preset,
		Source:      json.Source,
		Destination: json.Destination,
		Status:      types.JobQueued, // Status queued.
	}

	db := data.New()
	created := db.Jobs.CreateJob(job)
	if created == nil || created.ID == 0 {
		c.JSON(http.StatusInternalServerError, gin.H{
			"status":     http.StatusInternalServerError,
			"error":      "failed to create job",
			"error_code": "JOB_CREATE_FAILED",
		})
		return
	}

	// Create the encode relationship with the initial counter values.
	ed := types.Encode{
		JobID: created.ID,
		Progress: types.NullFloat64{
			NullFloat64: sql.NullFloat64{
				Float64: 0,
				Valid:   true,
			},
		},
		Probe: types.NullString{
			NullString: sql.NullString{
				String: "{}",
				Valid:  true,
			},
		},
		Options: types.NullString{
			NullString: sql.NullString{
				String: "{}",
				Valid:  true,
			},
		},
	}
	edCreated := db.Jobs.CreateEncode(ed)
	created.EncodeID = edCreated.EncodeID

	// Send to work queue with the execution generation fence.
	_, err := enqueuer.Enqueue(config.Get().WorkerJobName, work.Q{
		"guid":        created.GUID,
		"preset":      created.Preset,
		"source":      created.Source,
		"destination": created.Destination,
		"generation":  created.Generation,
	})
	if err != nil {
		log.Error("job create queue enqueue failed: ", err)
		// Compensate the database state so the job is never presented as
		// queued without a queue message. Operators can restart it once the
		// queue is healthy.
		if updErr := db.Jobs.UpdateJobStatusByID(int(created.ID), types.JobError); updErr != nil {
			log.Error("failed to mark enqueue-failed job as error: ", updErr)
		}
		created.Status = types.JobError
		c.JSON(http.StatusBadGateway, gin.H{
			"status":     http.StatusBadGateway,
			"message":    "queue enqueue failed: " + err.Error(),
			"error":      "queue enqueue failed: " + err.Error(),
			"error_code": jobflow.CodeEnqueueFailed,
			"job":        created,
		})
		return
	}

	// Create response.
	resp := response{
		Message: "Job created",
		Status:  200,
		Job:     created,
	}
	c.JSON(http.StatusCreated, resp)
}

func getJobsHandler(c *gin.Context) {
	page := c.DefaultQuery("page", "1")
	count := c.DefaultQuery("count", "10")
	pageInt, _ := strconv.Atoi(page)
	countInt, _ := strconv.Atoi(count)

	if page == "0" {
		pageInt = 1
	}

	var wg sync.WaitGroup
	var jobs *[]types.Job
	var jobsCount int

	db := data.New()
	wg.Add(1)
	go func() {
		jobs = db.Jobs.GetJobs((pageInt-1)*countInt, countInt)
		wg.Done()
	}()

	wg.Add(1)
	go func() {
		jobsCount = db.Jobs.GetJobsCount()
		wg.Done()
	}()
	wg.Wait()

	c.JSON(http.StatusOK, gin.H{
		"count": jobsCount,
		"items": jobs,
	})
}

func getJobsByIDHandler(c *gin.Context) {
	id := c.Param("id")
	jobInt, _ := strconv.Atoi(id)

	db := data.New()
	job, err := db.Jobs.GetJobByID(int64(jobInt))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"status":  http.StatusNotFound,
			"message": "Job does not exist",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status": http.StatusOK,
		"job":    job,
	})
}

func updateJobByIDHandler(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))
	user, _ := c.Get(JwtIdentityKey)

	// Role check.
	if !isAdminOrOperator(user) {
		c.JSON(http.StatusUnauthorized, gin.H{"message": "unauthorized"})
		return
	}

	// Decode json.
	var json updateRequest
	if err := c.ShouldBindJSON(&json); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	db := data.New()
	job, err := db.Jobs.GetJobByID(int64(id))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"status":  http.StatusNotFound,
			"message": "Job does not exist",
		})
		return
	}

	if json.Status != "" {
		job.Status = json.Status
	}

	updatedJob := db.Jobs.UpdateJobByID(id, *job)
	c.JSON(http.StatusOK, updatedJob)
}

func getJobStatusByIDHandler(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))

	// Update status.
	db := data.New()
	status, _ := db.Jobs.GetJobStatusByID(int64(id))

	c.JSON(http.StatusOK, gin.H{
		"status":     http.StatusOK,
		"job_status": status,
	})
}

// cancelJobByIDHandler applies the shared cancel state rule through the
// jobflow service. Cancelling a queued or running job converges to
// cancelled; cancelling an already-cancelled job is an explicit idempotent
// success; cancelling completed/errored jobs is a recognizable conflict
// and leaves the row untouched.
func cancelJobByIDHandler(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))
	user, _ := c.Get(JwtIdentityKey)

	// Role check.
	if !isAdminOrOperator(user) {
		c.JSON(http.StatusUnauthorized, gin.H{"message": "unauthorized"})
		return
	}

	job, outcome, err := newJobFlowService().Cancel(c.Request.Context(), int64(id))
	if err != nil {
		writeJobFlowError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":     http.StatusOK,
		"action":     outcome.Action,
		"result":     outcome.Result,
		"changed":    outcome.Changed,
		"generation": outcome.Generation,
		"message":    cancelMessage(outcome.Result),
		"job":        job,
	})
}

func cancelMessage(result string) string {
	if result == jobflow.ResultAlreadyCancelled {
		return "Job is already cancelled"
	}
	return "Job cancelled"
}

// restartJobByIDHandler applies the shared restart state rule through the
// jobflow service. Only cancelled/errored jobs are restartable: the
// transaction bumps the execution generation, resets progress/speed/fps and
// moves the row to restarting; the queue message carries the new generation.
// Delivery failure rolls the status back and returns a recognizable 502.
// Restarting a live (queued/running) or completed job is a 409 with a
// stable error code and no state change.
func restartJobByIDHandler(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))
	user, _ := c.Get(JwtIdentityKey)

	// Role check.
	if !isAdminOrOperator(user) {
		c.JSON(http.StatusUnauthorized, gin.H{"message": "unauthorized"})
		return
	}

	job, outcome, err := newJobFlowService().Restart(c.Request.Context(), int64(id))
	if err != nil {
		writeJobFlowError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":     http.StatusOK,
		"action":     outcome.Action,
		"result":     outcome.Result,
		"changed":    outcome.Changed,
		"generation": outcome.Generation,
		"message":    "Job restarted and re-queued",
		"job":        job,
	})
}
