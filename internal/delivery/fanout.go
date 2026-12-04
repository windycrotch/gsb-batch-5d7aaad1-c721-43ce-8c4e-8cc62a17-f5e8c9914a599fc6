package delivery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/rajputomsingh/relay/internal/endpoints"
	"github.com/rajputomsingh/relay/internal/lifecycle"
	"github.com/rajputomsingh/relay/internal/tenant"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Fanout creates per-endpoint delivery records for accepted events.
type Fanout struct {
	events     *mongo.Collection
	endpoints  *mongo.Collection
	deliveries *mongo.Collection
	aggregator *lifecycle.Aggregator
	logger     *slog.Logger
}

// NewFanout constructs a Fanout service.
func NewFanout(
	events *mongo.Collection,
	endpoints *mongo.Collection,
	deliveries *mongo.Collection,
	aggregator *lifecycle.Aggregator,
	logger *slog.Logger,
) *Fanout {
	if logger == nil {
		logger = slog.Default()
	}

	return &Fanout{
		events:     events,
		endpoints:  endpoints,
		deliveries: deliveries,
		aggregator: aggregator,
		logger:     logger,
	}
}

// Fan-out status values persisted on the event document.
const (
	FanoutStatusInProgress = "in_progress"
	FanoutStatusCompleted  = "completed"
	FanoutStatusIncomplete = "incomplete"
)

// CreateDeliveries inserts one delivery per matching enabled endpoint
// and records fan-out metadata on the tenant-owned event.
//
// All event, endpoint, and delivery operations are tenant-scoped.
func (f *Fanout) CreateDeliveries(
	ctx context.Context,
	tid tenant.TenantID,
	eventID bson.ObjectID,
	source string,
	eventType string,
) error {
	if tid == "" {
		return errors.New("fanout: tenant ID is required")
	}

	tenantID := string(tid)

	// Verify event ownership before creating any delivery records.
	var event bson.M
	err := f.events.FindOne(
		ctx,
		bson.M{
			"_id":       eventID,
			"tenant_id": tenantID,
		},
		options.FindOne().SetProjection(bson.M{"_id": 1}),
	).Decode(&event)

	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return fmt.Errorf(
				"fanout: event %s not found for tenant %q",
				eventID.Hex(),
				tenantID,
			)
		}

		return fmt.Errorf("fanout: verify event ownership: %w", err)
	}

	cursor, err := f.endpoints.Find(
		ctx,
		bson.M{
			"enabled":   true,
			"tenant_id": tenantID,
		},
		options.Find().SetProjection(bson.M{
			"_id":          1,
			"event_filter": 1,
			"max_attempts": 1,
		}),
	)
	if err != nil {
		return fmt.Errorf("load enabled endpoints: %w", err)
	}

	defer func() {
		if err := cursor.Close(ctx); err != nil {
			f.logger.Warn(
				"failed to close enabled endpoints cursor",
				"error", err,
			)
		}
	}()

	now := time.Now().UTC()

	matched := 0
	created := 0
	upsertFailed := 0
	var lastErr error

	for cursor.Next(ctx) {
		var ep endpoints.Endpoint
		if err := cursor.Decode(&ep); err != nil {
			return fmt.Errorf("decode endpoint: %w", err)
		}

		if !ep.EventFilter.Matches(source, eventType) {
			continue
		}

		matched++

		delivery := Delivery{
			TenantID:      tenantID,
			EventID:       eventID,
			EndpointID:    ep.ID,
			Status:        StatusPending,
			Attempts:      0,
			MaxAttempts:   ep.MaxAttempts,
			NextAttemptAt: nil,
			CreatedAt:     now,
			UpdatedAt:     now,
		}

		filter := bson.M{
			"tenant_id":   tenantID,
			"event_id":    eventID,
			"endpoint_id": ep.ID,
		}

		update := bson.M{
			"$setOnInsert": bson.M{
				"tenant_id":    tenantID,
				"status":       delivery.Status,
				"attempts":     delivery.Attempts,
				"max_attempts": delivery.MaxAttempts,
				"created_at":   delivery.CreatedAt,
				"updated_at":   delivery.UpdatedAt,
			},
		}

		result, err := f.deliveries.UpdateOne(
			ctx,
			filter,
			update,
			options.UpdateOne().SetUpsert(true),
		)
		if err != nil {
			if mongo.IsDuplicateKeyError(err) {
				// A concurrent fan-out (idempotent retry or reconciler
				// pass) inserted the same (event, endpoint) delivery
				// between our read and this upsert. The unique index
				// rejected our insert; confirm the record exists and
				// count it as present rather than as a failure.
				exists, checkErr := f.deliveryExists(
					ctx, tenantID, eventID, ep.ID,
				)
				if checkErr == nil && exists {
					continue
				}
				if checkErr != nil {
					err = checkErr
				}
			}

			upsertFailed++
			lastErr = err

			f.logger.Error(
				"fanout delivery upsert failed",
				"event_id", eventID.Hex(),
				"endpoint_id", ep.ID.Hex(),
				"error_type", fmt.Sprintf("%T", err),
			)
			continue
		}

		if result.UpsertedCount > 0 {
			created++
		}
	}

	if err := cursor.Err(); err != nil {
		return fmt.Errorf("iterate endpoints: %w", err)
	}

	fanoutStatus := FanoutStatusCompleted
	if upsertFailed > 0 {
		fanoutStatus = FanoutStatusIncomplete
	}

	setFields := bson.M{
		"fanout_status":         fanoutStatus,
		"fanout_expected_count": matched,
	}
	unsetFields := bson.M{}

	if upsertFailed > 0 {
		// Keep diagnosable evidence of the partial failure so operators
		// (and the reconciler) can see what still needs to converge.
		setFields["fanout_failed_count"] = upsertFailed
		setFields["fanout_last_error"] = truncateFanoutError(lastErr)
		unsetFields["fanout_completed_at"] = ""
	} else {
		setFields["fanout_completed_at"] = now
		unsetFields["fanout_failed_count"] = ""
		unsetFields["fanout_last_error"] = ""
	}

	update := bson.M{"$set": setFields}
	if len(unsetFields) > 0 {
		update["$unset"] = unsetFields
	}

	// Never update an event outside the authenticated tenant.
	eventFilter := bson.M{
		"_id":       eventID,
		"tenant_id": tenantID,
	}
	if upsertFailed > 0 {
		// A completed fan-out is terminal: a concurrent retry or
		// reconciler pass may have converged the event while this run
		// was in flight, and an incomplete marker must never regress it.
		eventFilter["fanout_status"] = bson.M{"$ne": FanoutStatusCompleted}
	}

	eventUpdate, err := f.events.UpdateOne(ctx, eventFilter, update)
	if err != nil {
		return fmt.Errorf("record fanout status: %w", err)
	}

	if eventUpdate.MatchedCount != 1 {
		if upsertFailed == 0 {
			return fmt.Errorf(
				"record fanout status: event %s not found for tenant %q",
				eventID.Hex(),
				tenantID,
			)
		}

		// The guarded incomplete write only misses when the event
		// vanished or a concurrent writer already completed the fan-out.
		converged, checkErr := f.fanoutAlreadyCompleted(ctx, tenantID, eventID)
		if checkErr != nil {
			return fmt.Errorf("record fanout status: %w", checkErr)
		}
		if !converged {
			return fmt.Errorf(
				"record fanout status: event %s not found for tenant %q",
				eventID.Hex(),
				tenantID,
			)
		}

		// Another writer converged the event; this run's transient
		// failures are superseded, so treat the run as successful.
		upsertFailed = 0
	}

	// Invoke the lifecycle aggregator so parent status reflects fan-out outcome.
	if f.aggregator != nil {
		aggregateCtx, cancel := context.WithTimeout(ctx, 5*time.Second)

		if err := f.aggregator.AggregateEvent(
			aggregateCtx,
			tid,
			eventID,
		); err != nil {
			f.logger.Error(
				"lifecycle aggregation failed after fanout",
				"event_id", eventID.Hex(),
				"error_type", fmt.Sprintf("%T", err),
			)
		}

		cancel()
	}

	if matched == 0 {
		f.logger.Warn(
			"event accepted with no matching endpoints",
			"event_id", eventID.Hex(),
			"source", source,
			"event_type", eventType,
		)
		return nil
	}

	if upsertFailed > 0 {
		f.logger.Warn(
			"fanout completed with failures",
			"event_id", eventID.Hex(),
			"matched", matched,
			"created", created,
			"failed", upsertFailed,
		)

		return fmt.Errorf(
			"fanout incomplete: %d of %d delivery upserts failed",
			upsertFailed,
			matched,
		)
	}

	f.logger.Info(
		"event fanned out to endpoints",
		"event_id", eventID.Hex(),
		"matched", matched,
		"created", created,
	)

	return nil
}

// ErrNoEndpoints indicates that fan-out was invoked with an empty endpoint set.
var ErrNoEndpoints = errors.New("no enabled endpoints")

// deliveryExists reports whether a delivery record already exists for the
// (tenant, event, endpoint) triple. Used to distinguish a benign concurrent
// insert (record present) from a genuine upsert failure (record absent).
func (f *Fanout) deliveryExists(
	ctx context.Context,
	tenantID string,
	eventID bson.ObjectID,
	endpointID bson.ObjectID,
) (bool, error) {
	err := f.deliveries.FindOne(
		ctx,
		bson.M{
			"tenant_id":   tenantID,
			"event_id":    eventID,
			"endpoint_id": endpointID,
		},
		options.FindOne().SetProjection(bson.M{"_id": 1}),
	).Decode(&bson.M{})
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// fanoutAlreadyCompleted reports whether the event's fan-out has already
// been marked completed by a concurrent writer.
func (f *Fanout) fanoutAlreadyCompleted(
	ctx context.Context,
	tenantID string,
	eventID bson.ObjectID,
) (bool, error) {
	var doc struct {
		FanoutStatus string `bson:"fanout_status"`
	}
	err := f.events.FindOne(
		ctx,
		bson.M{"_id": eventID, "tenant_id": tenantID},
		options.FindOne().SetProjection(bson.M{"fanout_status": 1}),
	).Decode(&doc)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return false, nil
		}
		return false, err
	}
	return doc.FanoutStatus == FanoutStatusCompleted, nil
}

// maxFanoutErrorLen bounds the diagnostic stored on the event document.
const maxFanoutErrorLen = 500

// truncateFanoutError renders err for persistence, capped in length so a
// pathological driver message cannot bloat the event document.
func truncateFanoutError(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if len(s) > maxFanoutErrorLen {
		return s[:maxFanoutErrorLen]
	}
	return s
}
