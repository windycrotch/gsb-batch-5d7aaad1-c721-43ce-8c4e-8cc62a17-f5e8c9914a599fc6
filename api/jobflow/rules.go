// Package jobflow owns the job state machine and the execution fencing
// rules shared by the HTTP server (api/server) and the worker
// (api/worker). Both sides must decide transitions with the same rules
// defined here; the database writes are conditional on the current status
// and execution generation so a stale or superseded execution can never
// overwrite a newer state or progress.
package jobflow

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/alfg/openencoder/api/types"
)

// Action labels used in API outcomes.
const (
	ActionCancel  = "cancel"
	ActionRestart = "restart"
)

// Outcome result labels.
const (
	ResultCancelled        = "cancelled"
	ResultAlreadyCancelled = "already_cancelled"
	ResultRestarted        = "restarted"
)

// Error codes are stable, machine-readable identifiers returned by the API
// so the console and operators can distinguish rejection reasons instead of
// relying on free-text messages.
type ErrorCode string

const (
	CodeNotFound          ErrorCode = "JOB_NOT_FOUND"
	CodeCompleted         ErrorCode = "JOB_COMPLETED"
	CodeFailed            ErrorCode = "JOB_FAILED"
	CodeAlreadyRunning    ErrorCode = "JOB_ALREADY_RUNNING"
	CodeNotRestartable    ErrorCode = "JOB_NOT_RESTARTABLE"
	CodeInvalidTransition ErrorCode = "JOB_INVALID_TRANSITION"
	CodeStateConflict     ErrorCode = "JOB_STATE_CONFLICT"
	CodeEnqueueFailed     ErrorCode = "QUEUE_ENQUEUE_FAILED"
)

// The canonical status sets live in api/types so the SQL layer and the rule
// engine can never drift.
var (
	LiveStatuses      = types.LiveJobStatuses
	TerminalStatuses  = types.TerminalJobStatuses
	RestartableStatus = types.RestartableJobStatuses
)

func containsStatus(status string, set []string) bool {
	for _, s := range set {
		if s == status {
			return true
		}
	}
	return false
}

// IsLive reports whether status represents a queued or running execution.
func IsLive(status string) bool { return containsStatus(status, LiveStatuses) }

// IsTerminal reports whether status is a settled terminal state.
func IsTerminal(status string) bool { return containsStatus(status, TerminalStatuses) }

// CanCancel reports whether a cancel request is accepted for status.
func CanCancel(status string) bool { return IsLive(status) || status == types.JobCancelled }

// CanRestart reports whether a restart request is accepted for status.
func CanRestart(status string) bool { return containsStatus(status, RestartableStatus) }

// ConflictError describes a rejected state transition. It carries the stable
// error code and the HTTP status the handler should return.
type ConflictError struct {
	Code          ErrorCode
	Message       string
	CurrentStatus string
	HTTPStatus    int
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("%s: %s (current_status=%s)", e.Code, e.Message, e.CurrentStatus)
}

// EnqueueError wraps a queue delivery failure. When this is returned the
// caller must not present the job as queued; the service compensates the
// database transition before returning it.
type EnqueueError struct {
	Err error
}

func (e *EnqueueError) Error() string { return "queue enqueue failed: " + e.Err.Error() }
func (e *EnqueueError) Unwrap() error { return e.Err }

// Sentinel errors used by the worker execution guard.
var (
	// ErrExecutionSuperseded is returned when a fenced write does not apply
	// because the job was cancelled or a newer generation started.
	ErrExecutionSuperseded = errors.New("job execution superseded by cancellation or a newer generation")
	// ErrExecutionCancelled is returned by a pipeline stage when the
	// execution observed its cancellation fence.
	ErrExecutionCancelled = errors.New("job execution cancelled")
	// ErrRestartStateChanged is returned by BeginRestart when the row is
	// no longer in a restartable state at the moment of the transaction.
	ErrRestartStateChanged = types.ErrRestartStateChanged
)

// Decision is the result of applying the shared transition rules to a
// current status.
type Decision struct {
	Allowed    bool
	HTTPStatus int
	Code       ErrorCode
	Message    string
	Outcome    string
}

func deny(httpStatus int, code ErrorCode, message string) Decision {
	return Decision{Allowed: false, HTTPStatus: httpStatus, Code: code, Message: message}
}

// DecideCancel applies the cancel rules to the current status.
//
//   - queued/restarting/downloading/probing/encoding/uploading -> cancel
//   - cancelled -> idempotent success (Outcome=already_cancelled)
//   - completed -> 409 JOB_COMPLETED
//   - error     -> 409 JOB_FAILED (restart is the recovery action)
func DecideCancel(current string) Decision {
	switch current {
	case types.JobCancelled:
		return Decision{
			Allowed: true, HTTPStatus: http.StatusOK, Outcome: ResultAlreadyCancelled,
			Message: "Job is already cancelled",
		}
	case types.JobCompleted:
		return deny(http.StatusConflict, CodeCompleted, "Cannot cancel a completed job")
	case types.JobError:
		return deny(http.StatusConflict, CodeFailed, "Cannot cancel a failed job; restart the job to run it again")
	}
	if IsLive(current) {
		return Decision{
			Allowed: true, HTTPStatus: http.StatusOK, Outcome: ResultCancelled,
			Message: "Job cancelled",
		}
	}
	return deny(http.StatusConflict, CodeInvalidTransition,
		fmt.Sprintf("Cannot cancel job in unrecognized status %q", current))
}

// DecideRestart applies the restart rules to the current status.
//
//   - cancelled/error -> restart and re-queue from generation+1
//   - any live status (including queued/restarting/encoding) ->
//     409 JOB_ALREADY_RUNNING
//   - completed -> 409 JOB_COMPLETED
func DecideRestart(current string) Decision {
	switch current {
	case types.JobCancelled, types.JobError:
		return Decision{
			Allowed: true, HTTPStatus: http.StatusOK, Outcome: ResultRestarted,
			Message: "Job restarted and re-queued",
		}
	case types.JobCompleted:
		return deny(http.StatusConflict, CodeCompleted, "Cannot restart a completed job")
	}
	if IsLive(current) {
		return deny(http.StatusConflict, CodeAlreadyRunning,
			fmt.Sprintf("Job is already %s; wait for it to finish or cancel it before restarting", current))
	}
	return deny(http.StatusConflict, CodeNotRestartable,
		fmt.Sprintf("Job in status %q cannot be restarted; only cancelled or errored jobs can", current))
}

func conflictFromDecision(d Decision, currentStatus string) *ConflictError {
	return &ConflictError{
		Code: d.Code, Message: d.Message, CurrentStatus: currentStatus, HTTPStatus: d.HTTPStatus,
	}
}

// Repository is the persistence surface the state machine needs. The
// concrete implementation lives in api/data; the conditional methods are
// what make the rules enforceable at the database boundary rather than
// only inside one process.
type Repository interface {
	GetJobByID(id int64) (*types.Job, error)
	GetJobByGUID(guid string) (*types.Job, error)

	// CancelJobIfLive atomically moves the job to cancelled only while
	// its status is in LiveStatuses. It returns the current generation
	// and changed=false when the conditional update matched no row.
	CancelJobIfLive(id int64) (generation int64, changed bool, err error)

	// BeginRestart runs the restart transaction: it re-checks the
	// restartable status under a row lock, bumps generation, resets the
	// encode counters to their initial values and sets status=restarting.
	// It returns the previous status and the new generation.
	BeginRestart(id int64) (prevStatus string, newGeneration int64, err error)

	// RollbackRestartStatus restores the previous terminal status when
	// queue delivery failed after BeginRestart.
	RollbackRestartStatus(id int64, prevStatus string) error

	// TransitionJobStatusFenced applies a worker status transition only
	// for the given guid/generation and when the current status is one
	// of from. Returns false (without error) when the fence rejected
	// the write.
	TransitionJobStatusFenced(guid string, generation int64, to string, from ...string) (applied bool, err error)

	// WriteEncodeProgressFenced updates progress/speed/fps only for the
	// matching generation and while the job is live.
	WriteEncodeProgressFenced(guid string, generation int64, progress float64, speed string, fps float64) (applied bool, err error)

	// WriteTransferProgressFenced updates only progress (download/upload
	// completion) under the same fence.
	WriteTransferProgressFenced(guid string, generation int64, progress float64) (applied bool, err error)

	// JobExecutionAlive reports whether the given generation still owns
	// a live job.
	JobExecutionAlive(guid string, generation int64) (alive bool, err error)
}

// Queue is the minimal queue-delivery surface used by the service. The
// server adapts the real gocraft/work enqueuer to it.
type Queue interface {
	Enqueue(jobName string, args map[string]interface{}) error
}

// Outcome describes the result of a cancel/restart request.
type Outcome struct {
	Action     string    `json:"action"`
	Changed    bool      `json:"changed"`
	Result     string    `json:"result"`
	Generation int64     `json:"generation,omitempty"`
	ErrorCode  ErrorCode `json:"error_code,omitempty"`
}
