package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"go.uber.org/zap"

	"github.com/arixbit/ginblade/internal/errcode"
	"github.com/arixbit/ginblade/internal/idempotency"
	"github.com/arixbit/ginblade/internal/model"
	"github.com/arixbit/ginblade/internal/task"
	applog "github.com/arixbit/ginblade/pkg/log"
)

// ExampleRepository is the persistence dependency used by ExampleService.
type ExampleRepository interface {
	Create(ctx context.Context, example *model.Example) error
	List(ctx context.Context, limit, offset int) ([]model.Example, int64, error)
}

// ExampleQueue is the async task queue boundary used by ExampleService.
type ExampleQueue interface {
	Available() bool
	Enqueue(ctx context.Context, t *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error)
}

const (
	// defaultAwaitPollInterval is how often a concurrent duplicate polls the
	// owner's submission record.
	defaultAwaitPollInterval = 5 * time.Millisecond
	// defaultAwaitTimeout bounds how long a duplicate waits for a concurrent
	// owner to finish. It stays below the HTTP request timeout so callers get
	// a definite answer instead of an abandoned request.
	defaultAwaitTimeout = 15 * time.Second
	// cleanupTimeout bounds best-effort state cleanup that must outlive a
	// canceled request context (for example during shutdown).
	cleanupTimeout = 2 * time.Second
)

// ExampleService handles the example application flow.
type ExampleService struct {
	repo  ExampleRepository
	queue ExampleQueue
	idem  idempotency.Store
	gate  *SubmitGate

	awaitPollInterval time.Duration
	awaitTimeout      time.Duration
}

// NewExampleService creates an ExampleService with the given repository.
//
// The queue is optional for compatibility with lightweight wiring and tests;
// when omitted or unavailable, task submission returns QueueUnavailable. An
// in-process idempotency store and an open shutdown gate are installed by
// default; production wiring replaces the store with a Redis-backed one via
// WithIdempotencyStore and shares the process gate via WithSubmitGate.
func NewExampleService(repo ExampleRepository, queue ...ExampleQueue) *ExampleService {
	var q ExampleQueue
	if len(queue) > 0 {
		q = queue[0]
	}
	return &ExampleService{
		repo:              repo,
		queue:             q,
		idem:              idempotency.NewMemoryStore(),
		gate:              NewSubmitGate(),
		awaitPollInterval: defaultAwaitPollInterval,
		awaitTimeout:      defaultAwaitTimeout,
	}
}

// WithIdempotencyStore replaces the submission idempotency store.
func (s *ExampleService) WithIdempotencyStore(store idempotency.Store) *ExampleService {
	if store != nil {
		s.idem = store
	}
	return s
}

// WithSubmitGate replaces the shutdown admission gate.
func (s *ExampleService) WithSubmitGate(gate *SubmitGate) *ExampleService {
	if gate != nil {
		s.gate = gate
	}
	return s
}

// SubmitGate exposes the service's admission gate for process shutdown wiring
// and tests.
func (s *ExampleService) SubmitGate() *SubmitGate {
	if s.gate == nil {
		s.gate = NewSubmitGate()
	}
	return s.gate
}

// CreateExampleReq is the request body for creating an example.
type CreateExampleReq struct {
	Name string `json:"name" binding:"required"`
}

// Create creates a new example.
func (s *ExampleService) Create(ctx context.Context, req *CreateExampleReq) (*model.Example, error) {
	example := model.Example{Name: req.Name}
	if err := s.repo.Create(ctx, &example); err != nil {
		applog.FromContext(ctx).Error("failed to create example", zap.Error(err))
		return nil, errcode.DatabaseError
	}
	return &example, nil
}

// EnqueueExampleTaskReq is the request body for publishing an example task.
// RequestID is caller-generated and is the stable idempotency key.
type EnqueueExampleTaskReq struct {
	Name      string `json:"name" binding:"required"`
	RequestID string `json:"request_id" binding:"required"`
}

// EnqueueExampleTaskRes is the response for publishing an example task.
// Repeat submissions for the same request_id return the same business result.
type EnqueueExampleTaskRes struct {
	Queued    bool   `json:"queued"`
	RequestID string `json:"request_id,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
}

// EnqueueTask publishes an example async task idempotently keyed by
// req.RequestID. The state machine guarantees:
//
//   - the first successful claim is the only caller that enqueues;
//   - serial and concurrent duplicates replay the stored successful result;
//   - a failed delivery releases the claim so the request id can be retried;
//   - once the shutdown gate is closed, new submissions are rejected with
//     SERVICE_SHUTTING_DOWN and nothing is enqueued.
func (s *ExampleService) EnqueueTask(ctx context.Context, req *EnqueueExampleTaskReq) (*EnqueueExampleTaskRes, error) {
	if req == nil {
		return nil, errcode.InvalidParams
	}
	requestID := strings.TrimSpace(req.RequestID)
	if err := idempotency.ValidateRequestID(requestID); err != nil {
		applog.FromContext(ctx).Warn("invalid example task request_id", zap.Error(err))
		return nil, errcode.InvalidParams
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, errcode.InvalidParams
	}

	if !s.gate.Enter() {
		applog.FromContext(ctx).Warn("rejecting example task submission during shutdown",
			zap.String("request_id", requestID))
		return nil, errcode.ServiceShuttingDown
	}
	defer s.gate.Leave()

	// Claim -> deliver -> complete is a small state machine. Duplicates that
	// find a pending claim wait for the owner's terminal state and then loop to
	// replay or take over after a release.
	for {
		claimed, rec, err := s.idem.Claim(ctx, requestID, name)
		if err != nil {
			applog.FromContext(ctx).Error("failed to claim example task request",
				zap.String("request_id", requestID), zap.Error(err))
			return nil, errcode.QueueError
		}

		if claimed {
			return s.deliverClaimed(ctx, requestID, name)
		}

		if rec != nil && rec.Status == idempotency.StatusSucceeded {
			return responseFromRecord(rec), nil
		}

		if err := s.waitForClaimOutcome(ctx, requestID); err != nil {
			if errors.Is(err, errAwaitTimeout) {
				applog.FromContext(ctx).Error("timed out waiting for concurrent example task submission",
					zap.String("request_id", requestID))
				return nil, errcode.QueueError
			}
			applog.FromContext(ctx).Error("failed while waiting for example task submission",
				zap.String("request_id", requestID), zap.Error(err))
			return nil, errcode.QueueError
		}
		// The owner completed (loop replays), released after failure (loop
		// claims and retries), or the claim expired (same).
	}
}

var errAwaitTimeout = errors.New("service: timed out waiting for idempotent submission")

// waitForClaimOutcome polls the record until it reaches a terminal state,
// disappears, the request context ends, or the await deadline elapses.
func (s *ExampleService) waitForClaimOutcome(ctx context.Context, requestID string) error {
	poll := s.awaitPollInterval
	if poll <= 0 {
		poll = defaultAwaitPollInterval
	}
	timeout := s.awaitTimeout
	if timeout <= 0 {
		timeout = defaultAwaitTimeout
	}

	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return errAwaitTimeout
		case <-ticker.C:
		}

		rec, err := s.idem.Get(ctx, requestID)
		if err != nil {
			return err
		}
		if rec == nil || rec.Status == idempotency.StatusSucceeded {
			return nil
		}
	}
}

// deliverClaimed performs the actual queue delivery for the caller that owns
// the pending claim.
func (s *ExampleService) deliverClaimed(ctx context.Context, requestID, name string) (*EnqueueExampleTaskRes, error) {
	deterministicTaskID := idempotency.TaskIDFor(requestID)

	t, err := task.NewExampleTaskWithRequestID(name, requestID, applog.TraceIDFrom(ctx))
	if err != nil {
		applog.FromContext(ctx).Error("failed to create example task", zap.Error(err))
		s.releaseClaim(ctx, requestID)
		return nil, errcode.QueueError
	}

	if s.queue == nil || !s.queue.Available() {
		s.releaseClaim(ctx, requestID)
		return nil, errcode.QueueUnavailable
	}

	info, enqueueErr := s.queue.Enqueue(ctx, t, asynq.TaskID(deterministicTaskID))
	if enqueueErr != nil {
		if errors.Is(enqueueErr, asynq.ErrTaskIDConflict) {
			// The deterministic task already exists in the queue (typically a
			// crash between enqueue and record completion). It is already
			// delivered; converge the record and return the stable result.
			applog.FromContext(ctx).Info("example task already exists in queue for request_id",
				zap.String("request_id", requestID), zap.String("task_id", deterministicTaskID))
			s.completeRecord(ctx, requestID, deterministicTaskID)
			return &EnqueueExampleTaskRes{
				Queued:    true,
				RequestID: requestID,
				TaskID:    deterministicTaskID,
			}, nil
		}

		applog.FromContext(ctx).Error("failed to enqueue example task",
			zap.String("request_id", requestID), zap.Error(enqueueErr))
		// Release the claim so the caller can retry the same request_id.
		s.releaseClaim(ctx, requestID)
		return nil, errcode.QueueError
	}

	taskID := deterministicTaskID
	if info != nil && info.ID != "" {
		taskID = info.ID
	}

	// The task is durably enqueued before the success record is written. A
	// record-write failure must not turn a delivered task into a failure: the
	// deterministic TaskID plus the worker marker prevent duplicate effects.
	s.completeRecord(ctx, requestID, taskID)

	return &EnqueueExampleTaskRes{
		Queued:    true,
		RequestID: requestID,
		TaskID:    taskID,
	}, nil
}

func (s *ExampleService) completeRecord(ctx context.Context, requestID, taskID string) {
	completeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := s.idem.Complete(completeCtx, requestID, taskID); err != nil {
		applog.FromContext(ctx).Error("failed to complete idempotency record",
			zap.String("request_id", requestID), zap.Error(err))
	}
}

func (s *ExampleService) releaseClaim(ctx context.Context, requestID string) {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := s.idem.Release(releaseCtx, requestID); err != nil {
		applog.FromContext(ctx).Warn("failed to release idempotency claim",
			zap.String("request_id", requestID), zap.Error(err))
	}
}

func responseFromRecord(rec *idempotency.Record) *EnqueueExampleTaskRes {
	return &EnqueueExampleTaskRes{
		Queued:    rec.Queued || rec.Status == idempotency.StatusSucceeded,
		RequestID: rec.RequestID,
		TaskID:    rec.TaskID,
	}
}

// ListExamplesReq is the request query for listing examples.
type ListExamplesReq struct {
	Limit  int `form:"limit" binding:"omitempty,min=1,max=100"`
	Offset int `form:"offset" binding:"omitempty,min=0"`
}

// ListExamplesRes is the response for listing examples.
type ListExamplesRes struct {
	Examples []model.Example `json:"examples"`
	Total    int64           `json:"total"`
}

// List returns a paginated list of examples.
func (s *ExampleService) List(ctx context.Context, req *ListExamplesReq) (*ListExamplesRes, error) {
	if req.Limit == 0 {
		req.Limit = 20
	}
	examples, total, err := s.repo.List(ctx, req.Limit, req.Offset)
	if err != nil {
		applog.FromContext(ctx).Error("failed to list examples", zap.Error(err))
		return nil, errcode.DatabaseError
	}

	return &ListExamplesRes{Examples: examples, Total: total}, nil
}
