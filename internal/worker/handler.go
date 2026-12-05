package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/arixbit/ginblade/internal/idempotency"
	"github.com/arixbit/ginblade/internal/task"
	"github.com/arixbit/ginblade/internal/taskqueue"
	"github.com/arixbit/ginblade/pkg/cache"
	applog "github.com/arixbit/ginblade/pkg/log"
)

// dedupCleanupTimeout bounds marker release after a failed effect; it must
// outlive the possibly-canceled task context.
const dedupCleanupTimeout = 2 * time.Second

// ExampleEffectFunc performs the business effect of an example task. It is
// injectable so the once-only dedup gate can be unit tested with a counter;
// when unset the handler logs the execution (the sample business effect).
type ExampleEffectFunc func(ctx context.Context, payload task.ExamplePayload) error

// Deps collects shared dependencies for async task handlers.
type Deps struct {
	DB    *gorm.DB
	Cache *cache.Client
	RDB   *redis.Client
	Queue *taskqueue.Queue

	// Dedup guards the example business effect by request_id. When nil the
	// handler falls back to a NopMarker and executes every task (legacy
	// behavior for payloads without request_id and direct handler tests).
	Dedup idempotency.Marker
	// ExampleEffect overrides the default logging business effect.
	ExampleEffect ExampleEffectFunc
}

// HandleExampleTask processes the example async task. Duplicate deliveries
// carrying the same request_id are acknowledged and skipped so the business
// effect happens at most once per request_id.
func (d *Deps) HandleExampleTask(ctx context.Context, t *asynq.Task) error {
	var p task.ExamplePayload
	if err := json.Unmarshal(t.Payload(), &p); err != nil {
		return fmt.Errorf("unmarshal example payload: %w", err)
	}

	requestID := strings.TrimSpace(p.RequestID)
	if requestID == "" {
		// Tasks produced before request_id dedup existed (or synthetic tasks
		// without an id) keep the legacy direct-execution behavior.
		return d.runExampleEffect(ctx, p)
	}

	marker := d.dedupMarker()
	acquired, err := marker.MarkOnce(ctx, requestID)
	if err != nil {
		// Fail the task so asynq retries it; the marker state is untouched or
		// idempotent on retry.
		return fmt.Errorf("mark example task request %q processed: %w", requestID, err)
	}
	if !acquired {
		applog.FromContext(ctx).Info("duplicate example task delivery skipped",
			zap.String("request_id", requestID),
			zap.String("name", p.Name))
		return nil
	}

	if err := d.runExampleEffect(ctx, p); err != nil {
		// The effect did not succeed: release the marker so an asynq retry
		// can perform the effect instead of being permanently skipped.
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dedupCleanupTimeout)
		defer cancel()
		if releaseErr := marker.ReleaseMarker(releaseCtx, requestID); releaseErr != nil {
			applog.FromContext(ctx).Warn("failed to release example dedup marker",
				zap.String("request_id", requestID), zap.Error(releaseErr))
		}
		return err
	}
	return nil
}

func (d *Deps) dedupMarker() idempotency.Marker {
	if d != nil && d.Dedup != nil {
		return d.Dedup
	}
	return idempotency.NopMarker{}
}

func (d *Deps) runExampleEffect(ctx context.Context, p task.ExamplePayload) error {
	if d != nil && d.ExampleEffect != nil {
		return d.ExampleEffect(ctx, p)
	}
	applog.FromContext(ctx).Info("example task executed",
		zap.String("name", p.Name),
		zap.String("request_id", strings.TrimSpace(p.RequestID)),
		zap.Bool("db_available", d != nil && d.DB != nil),
	)
	return nil
}

// RegisterHandlers registers all async task handlers on mux.
func RegisterHandlers(mux *asynq.ServeMux, deps *Deps) {
	if mux == nil {
		return
	}
	registerTraceMiddleware(mux)
	if deps == nil {
		deps = &Deps{}
	}
	mux.HandleFunc(task.TypeExampleTask, deps.HandleExampleTask)
}
