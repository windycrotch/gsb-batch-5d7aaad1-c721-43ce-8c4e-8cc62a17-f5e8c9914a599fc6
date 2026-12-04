package router

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"kassette.ai/kassette-server/integrations"
	jobsdb "kassette.ai/kassette-server/jobs"
	"kassette.ai/kassette-server/utils/logger"
)

// DeliveryResult is the outcome of handing one job's payload to a destination.
type DeliveryResult struct {
	// StatusCode is the destination-level HTTP-ish status. 2xx means the
	// destination accepted the request as a whole.
	StatusCode int
	// ErrMsg carries a human readable failure reason when StatusCode is not 2xx.
	ErrMsg string
	// FailedEvents holds the individual events the destination could not accept
	// even though the request itself succeeded (partial failure). These are
	// re-queued as fresh jobs while the original job is marked succeeded.
	FailedEvents []interface{}
}

// DestinationSender delivers a single job payload to one destination. Abstracting
// this behind an interface lets the lifecycle worker run against real destinations
// in production and deterministic fakes in tests.
type DestinationSender interface {
	Send(jobID int64, destinationID int, payload json.RawMessage) DeliveryResult
}

// senderFunc adapts a plain function to DestinationSender.
type senderFunc func(jobID int64, destinationID int, payload json.RawMessage) DeliveryResult

func (f senderFunc) Send(jobID int64, destinationID int, payload json.RawMessage) DeliveryResult {
	return f(jobID, destinationID, payload)
}

// lifecycleConfig controls the worker loop timing. Zero values fall back to the
// package defaults so callers only need to set the fields they care about.
type lifecycleConfig struct {
	workers      int
	batchSize    int
	pollInterval time.Duration
}

func (c lifecycleConfig) withDefaults() lifecycleConfig {
	if c.workers <= 0 {
		c.workers = MAX_PROCESS_WORKER
	}
	if c.batchSize <= 0 {
		c.batchSize = DB_BATCH_FETCH_SIZE
	}
	if c.pollInterval <= 0 {
		c.pollInterval = 2 * time.Second
	}
	return c
}

// Lifecycle runs the router job loop on top of the jobsdb atomic state machine:
//
//	Claim (durable executing lease) -> Send -> Complete (terminal or backoff)
//
// It is safe to run several workers concurrently because Claim uses database row
// locks (FOR UPDATE SKIP LOCKED). Cancellation of the context drains in-flight
// workers: any job still executing when the process stops is left in the executing
// state and is reclaimed to a retryable state on the next startup, so no job is
// lost and no accepted delivery is duplicated beyond the unavoidable at-least-once
// retry of an interrupted request.
type Lifecycle struct {
	jobsDB *jobsdb.HandleT
	sender DestinationSender
	cfg    lifecycleConfig

	// enqueueFailedEvents persists the partially-failed events as new jobs. It is a
	// field so tests can capture the events instead of touching the database.
	enqueueFailedEvents func(events []interface{}, destinationID int)

	// onResult, when set, is invoked after each job is delivered, before the
	// outcome is persisted. It lets the router update metrics without coupling the
	// lifecycle to the stats package.
	onResult func(destinationID int, result DeliveryResult)

	wg      sync.WaitGroup
	started bool
	mu      sync.Mutex
}

// NewLifecycle builds a router lifecycle over the given jobs DB and sender.
func NewLifecycle(jobsDB *jobsdb.HandleT, sender DestinationSender, workers, batchSize int, pollInterval time.Duration) *Lifecycle {
	lc := &Lifecycle{
		jobsDB: jobsDB,
		sender: sender,
		cfg: lifecycleConfig{
			workers:      workers,
			batchSize:    batchSize,
			pollInterval: pollInterval,
		}.withDefaults(),
	}
	lc.enqueueFailedEvents = lc.defaultEnqueueFailedEvents
	return lc
}

// SetResultCallback registers a metrics/observability hook invoked per delivery.
func (lc *Lifecycle) SetResultCallback(cb func(destinationID int, result DeliveryResult)) {
	lc.onResult = cb
}

// Start launches the worker pool. It is a no-op if already started.
func (lc *Lifecycle) Start(ctx context.Context) {
	lc.mu.Lock()
	if lc.started {
		lc.mu.Unlock()
		return
	}
	lc.started = true
	lc.mu.Unlock()

	for i := 0; i < lc.cfg.workers; i++ {
		lc.wg.Add(1)
		go lc.worker(ctx, i)
	}
	logger.Info(fmt.Sprintf("Router lifecycle started with %d workers", lc.cfg.workers))
}

// Stop blocks until every worker has stopped processing. Call it after cancelling
// the context during graceful shutdown.
func (lc *Lifecycle) Stop() {
	lc.wg.Wait()
}

func (lc *Lifecycle) worker(ctx context.Context, index int) {
	defer lc.wg.Done()
	logger.Info(fmt.Sprintf("Router lifecycle worker %d started", index))

	for {
		select {
		case <-ctx.Done():
			logger.Info(fmt.Sprintf("Router lifecycle worker %d stopping", index))
			return
		default:
		}

		// Claim is atomic: each returned job is durably leased to this worker and
		// cannot be returned to another worker.
		jobs, err := lc.jobsDB.Claim(nil, lc.cfg.batchSize)
		if err != nil {
			logger.Error(fmt.Sprintf("Worker %d claim error: %v", index, err))
			if !sleep(ctx, lc.cfg.pollInterval) {
				return
			}
			continue
		}
		if len(jobs) == 0 {
			if !sleep(ctx, lc.cfg.pollInterval) {
				return
			}
			continue
		}

		results := make([]jobsdb.CompleteJobResult, 0, len(jobs))
		for _, job := range jobs {
			// Note: we deliberately do not stop mid-batch on cancellation. A job
			// that has already been delivered MUST have its outcome recorded,
			// otherwise startup reclaim would re-deliver it. Finishing the claimed
			// batch keeps delivery at-least-once without duplicating successes. The
			// context is re-checked at the top of the next loop iteration.
			results = append(results, lc.processOne(job))
		}

		if len(results) > 0 {
			if err := lc.jobsDB.CompleteJobs(results); err != nil {
				// The jobs remain executing. They will be reclaimed on restart,
				// which preserves at-least-once delivery rather than losing them.
				logger.Error(fmt.Sprintf("Worker %d failed to persist job outcomes: %v", index, err))
			}
		}

		// After a full claim/process/complete cycle, honor a pending shutdown.
		if ctx.Err() != nil {
			logger.Info(fmt.Sprintf("Router lifecycle worker %d stopping after batch drain", index))
			return
		}
	}
}

// processOne delivers a single claimed job and translates the delivery outcome
// into a lifecycle completion result, including partial-failure re-queueing.
func (lc *Lifecycle) processOne(job *jobsdb.JobT) jobsdb.CompleteJobResult {
	destinationID := int(gjson.Get(string(job.Parameters), "destination_id").Int())
	attempt := job.LastJobStatus.AttemptNum
	if attempt < 1 {
		attempt = 1
	}

	res := lc.sender.Send(job.JobID, destinationID, job.EventPayload)
	if lc.onResult != nil {
		lc.onResult(destinationID, res)
	}

	out := jobsdb.CompleteJobResult{
		JobID:   job.JobID,
		Attempt: attempt,
	}

	if res.StatusCode == 200 || res.StatusCode == 202 {
		// Destination accepted the request. Events it individually rejected become
		// their own jobs; the original job itself is a success.
		if len(res.FailedEvents) > 0 {
			lc.enqueueFailedEvents(res.FailedEvents, destinationID)
		}
		out.Succeeded = true
		return out
	}

	out.Succeeded = false
	out.ErrorCode = strconv.Itoa(res.StatusCode)
	payload := map[string]string{"error": res.ErrMsg}
	raw, _ := json.Marshal(payload)
	out.ErrorResponse = raw
	return out
}

// defaultEnqueueFailedEvents stores partially failed events as a brand new job so
// they continue through the same lifecycle independently of the original job.
func (lc *Lifecycle) defaultEnqueueFailedEvents(events []interface{}, destinationID int) {
	batchPayload := integrations.BatchPayloadT{Payload: events}
	raw, err := json.Marshal([]interface{}{batchPayload})
	if err != nil {
		logger.Error(fmt.Sprintf("Failed to marshal partial-failure events: %v", err))
		return
	}
	newJob := jobsdb.JobT{
		UUID:         uuid.New(),
		Parameters:   []byte(fmt.Sprintf(`{"destination_id": "%d"}`, destinationID)),
		CreatedAt:    time.Now(),
		ExpireAt:     time.Now(),
		CustomVal:    "",
		EventPayload: raw,
	}
	if _, ok := lc.jobsDB.Store([]*jobsdb.JobT{&newJob}); !ok {
		logger.Error("Failed to store partial-failure job")
	}
}

// sleep waits for d or until the context is cancelled. It returns false when the
// worker should stop.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
