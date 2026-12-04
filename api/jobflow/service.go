package jobflow

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/alfg/openencoder/api/types"
)

// Service implements the server-side cancel/restart orchestration using the
// shared rules. The HTTP handlers are thin adapters over this service so
// the exact same transition logic is exercised by the real endpoints.
type Service struct {
	Repo         Repository
	Queue        Queue
	JobName      string
	Registry     *Registry
	DrainTimeout time.Duration
}

// NewService creates a jobflow service. DrainTimeout bounds how long a
// restart waits for a same-process old execution to finish winding down
// after the generation fence has been committed. Zero defaults to 2s.
func NewService(repo Repository, queue Queue, jobName string, registry *Registry) *Service {
	return &Service{
		Repo:         repo,
		Queue:        queue,
		JobName:      jobName,
		Registry:     registry,
		DrainTimeout: 2 * time.Second,
	}
}

// Cancel applies the cancel transition for job id. It returns the
// (possibly updated) job and an Outcome. A rejected transition is returned
// as *ConflictError; a missing job as *ConflictError with CodeNotFound.
func (s *Service) Cancel(_ context.Context, id int64) (*types.Job, *Outcome, error) {
	job, err := s.Repo.GetJobByID(id)
	if err != nil || job == nil || job.ID == 0 {
		return nil, nil, &ConflictError{Code: CodeNotFound, Message: "Job does not exist", HTTPStatus: http.StatusNotFound}
	}

	decision := DecideCancel(job.Status)
	if !decision.Allowed {
		return job, nil, conflictFromDecision(decision, job.Status)
	}

	if decision.Outcome == ResultAlreadyCancelled {
		return job, &Outcome{
			Action: ActionCancel, Changed: false, Result: ResultAlreadyCancelled,
			Generation: job.Generation,
		}, nil
	}

	generation, changed, err := s.Repo.CancelJobIfLive(id)
	if err != nil {
		return job, nil, err
	}
	if !changed {
		// A concurrent transition won the race; re-read and apply the same
		// rules to the new state instead of forcing the write.
		current, gErr := s.Repo.GetJobByID(id)
		if gErr != nil || current == nil || current.ID == 0 {
			return job, nil, &ConflictError{
				Code: CodeStateConflict, Message: "Job state changed concurrently; retry the request",
				CurrentStatus: job.Status, HTTPStatus: http.StatusConflict,
			}
		}
		d := DecideCancel(current.Status)
		if d.Outcome == ResultAlreadyCancelled {
			return current, &Outcome{
				Action: ActionCancel, Changed: false, Result: ResultAlreadyCancelled,
				Generation: current.Generation,
			}, nil
		}
		if !d.Allowed {
			return current, nil, conflictFromDecision(d, current.Status)
		}
		// The conditional update missed for another reason; surface the
		// conflict rather than reporting a successful cancel.
		return current, nil, conflictFromDecision(d, current.Status)
	}

	// Prompt an in-process worker (if this server process also runs one) to
	// interrupt immediately. Cross-process workers observe the cancelled
	// status through their fenced liveness/progress checks.
	if s.Registry != nil {
		s.Registry.RequestCancel(job.GUID)
	}

	job.Status = types.JobCancelled
	job.Generation = generation
	return job, &Outcome{
		Action: ActionCancel, Changed: true, Result: ResultCancelled, Generation: generation,
	}, nil
}

// Restart applies the restart transition for job id. The restart
// transaction (generation bump + encode reset + status=restarting) commits
// BEFORE the queue message is published; if enqueue fails the status is
// rolled back to the previous terminal state and an *EnqueueError is
// returned so the handler can emit a recognizable failure.
func (s *Service) Restart(_ context.Context, id int64) (*types.Job, *Outcome, error) {
	job, err := s.Repo.GetJobByID(id)
	if err != nil || job == nil || job.ID == 0 {
		return nil, nil, &ConflictError{Code: CodeNotFound, Message: "Job does not exist", HTTPStatus: http.StatusNotFound}
	}

	decision := DecideRestart(job.Status)
	if !decision.Allowed {
		return job, nil, conflictFromDecision(decision, job.Status)
	}

	prevStatus, newGeneration, err := s.Repo.BeginRestart(id)
	if err != nil {
		if errors.Is(err, ErrRestartStateChanged) {
			current, _ := s.Repo.GetJobByID(id)
			status := job.Status
			if current != nil {
				status = current.Status
			}
			d := DecideRestart(status)
			if !d.Allowed {
				return current, nil, conflictFromDecision(d, status)
			}
			return current, nil, &ConflictError{
				Code: CodeStateConflict, Message: "Job state changed concurrently; retry the request",
				CurrentStatus: status, HTTPStatus: http.StatusConflict,
			}
		}
		return job, nil, err
	}

	// The generation fence is now committed: the previous execution can no
	// longer persist anything. For an execution running in this same
	// process, give it a bounded moment to observe the fence and finish so
	// the new attempt starts after the old one has stopped writing.
	if s.Registry != nil {
		s.Registry.WaitStopped(job.GUID, job.Generation, s.DrainTimeout)
	}

	args := map[string]interface{}{
		"guid":        job.GUID,
		"preset":      job.Preset,
		"source":      job.Source,
		"destination": job.Destination,
		"generation":  newGeneration,
	}
	if err := s.Queue.Enqueue(s.JobName, args); err != nil {
		// Do not leave the job looking restarting/queued with no message.
		if rbErr := s.Repo.RollbackRestartStatus(id, prevStatus); rbErr != nil {
			// The rollback failed too; surface both so the operator can
			// repair the row. The generation bump remains, which still
			// fences any stale execution.
			return job, nil, fmt.Errorf("enqueue failed (%w) and rollback to %q failed: %v",
				&EnqueueError{Err: err}, prevStatus, rbErr)
		}
		return job, nil, &EnqueueError{Err: err}
	}

	updated, err := s.Repo.GetJobByID(id)
	if err != nil || updated == nil || updated.ID == 0 {
		updated = job
		updated.Status = types.JobRestarting
		updated.Generation = newGeneration
	}
	return updated, &Outcome{
		Action: ActionRestart, Changed: true, Result: ResultRestarted, Generation: newGeneration,
	}, nil
}
