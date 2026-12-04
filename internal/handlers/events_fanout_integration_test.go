package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rajputomsingh/relay/internal/delivery"
	"github.com/rajputomsingh/relay/internal/lifecycle"
	"github.com/rajputomsingh/relay/internal/tenant"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// eventsFanoutFixture wires a real EventsHandler with a real Fanout and
// Aggregator against a test MongoDB, mirroring production wiring.
type eventsFanoutFixture struct {
	db         *mongo.Database
	events     *mongo.Collection
	endpoints  *mongo.Collection
	deliveries *mongo.Collection
	aggregator *lifecycle.Aggregator
	fanout     *delivery.Fanout
	mux        *http.ServeMux
}

func newEventsFanoutFixture(t *testing.T, dbName string) *eventsFanoutFixture {
	t.Helper()

	_, db := connectTestDB(t, dbName)

	fx := &eventsFanoutFixture{
		db:         db,
		events:     db.Collection("events"),
		endpoints:  db.Collection("endpoints"),
		deliveries: db.Collection("deliveries"),
	}
	fx.aggregator = lifecycle.NewAggregator(fx.events, fx.deliveries)
	fx.fanout = delivery.NewFanout(
		fx.events, fx.endpoints, fx.deliveries, fx.aggregator, nil,
	)
	fx.mux = http.NewServeMux()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// The idempotency and delivery-identity contracts rely on these
	// indexes; provision them the same way production does.
	if _, err := fx.events.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "tenant_id", Value: 1},
			{Key: "idempotency_key", Value: 1},
		},
		Options: options.Index().
			SetUnique(true).
			SetName("uniq_event_tenant_idempotency"),
	}); err != nil {
		t.Fatalf("create event idempotency index: %v", err)
	}
	if _, err := fx.deliveries.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "event_id", Value: 1},
			{Key: "endpoint_id", Value: 1},
		},
		Options: options.Index().
			SetUnique(true).
			SetName("uniq_delivery_event_endpoint"),
	}); err != nil {
		t.Fatalf("create delivery identity index: %v", err)
	}

	return fx
}

func (fx *eventsFanoutFixture) registerHandler(t *testing.T, fanout FanoutService) {
	t.Helper()
	NewEventsHandler(
		fx.events, fx.deliveries, testAPIKey, fanout, fx.aggregator,
	).Register(fx.mux)
}

func (fx *eventsFanoutFixture) seedEndpoint(t *testing.T) bson.ObjectID {
	t.Helper()

	id := bson.NewObjectID()
	now := time.Now().UTC()
	if _, err := fx.endpoints.InsertOne(context.Background(), bson.M{
		"_id":          id,
		"tenant_id":    testTenantID,
		"name":         "ep-" + id.Hex(),
		"url":          "https://example.invalid/hook",
		"enabled":      true,
		"max_attempts": 3,
		"created_at":   now,
		"updated_at":   now,
	}); err != nil {
		t.Fatalf("seed endpoint: %v", err)
	}
	return id
}

func (fx *eventsFanoutFixture) postEvent(key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(
		http.MethodPost,
		"/v1/events",
		strings.NewReader(
			`{"source":"billing","event_type":"invoice.paid","data":{"k":"v"}}`,
		),
	)
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(
		tenant.WithTenant(req.Context(), tenant.TenantID(testTenantID)),
	)

	rec := httptest.NewRecorder()
	fx.mux.ServeHTTP(rec, req)
	return rec
}

func (fx *eventsFanoutFixture) readEvent(t *testing.T, key string) bson.M {
	t.Helper()

	var got bson.M
	if err := fx.events.FindOne(
		context.Background(),
		bson.M{"tenant_id": testTenantID, "idempotency_key": key},
	).Decode(&got); err != nil {
		t.Fatalf("read event by key %q: %v", key, err)
	}
	return got
}

func (fx *eventsFanoutFixture) deliveryCount(t *testing.T, eventID bson.ObjectID) int64 {
	t.Helper()

	count, err := fx.deliveries.CountDocuments(
		context.Background(),
		bson.M{"event_id": eventID},
	)
	if err != nil {
		t.Fatalf("count deliveries: %v", err)
	}
	return count
}

// toggleFanout wraps the real fan-out and simulates a store outage: while
// failing is set, every fan-out attempt errors before touching MongoDB.
type toggleFanout struct {
	inner   *delivery.Fanout
	failing atomic.Bool
}

func (f *toggleFanout) CreateDeliveries(
	ctx context.Context,
	tid tenant.TenantID,
	eventID bson.ObjectID,
	source string,
	eventType string,
) error {
	if f.failing.Load() {
		return errors.New("delivery store temporarily unavailable")
	}
	return f.inner.CreateDeliveries(ctx, tid, eventID, source, eventType)
}

// TestCreateEventFanoutFailureRetryableThenConverges covers the main failure
// path: the first submission persists the event but fan-out cannot run, so
// the API must answer with an explicit retryable result; once the store
// recovers, resubmitting the same Idempotency-Key completes the fan-out.
func TestCreateEventFanoutFailureRetryableThenConverges(t *testing.T) {
	fx := newEventsFanoutFixture(t, "relay_events_fanout_outage")
	fx.seedEndpoint(t)

	gate := &toggleFanout{inner: fx.fanout}
	gate.failing.Store(true)
	fx.registerHandler(t, gate)

	key := "outage-key-1"

	first := fx.postEvent(key)
	if first.Code != http.StatusServiceUnavailable {
		t.Fatalf("first submit: status = %d, want 503; body=%s",
			first.Code, first.Body.String())
	}

	var failBody map[string]any
	if err := json.Unmarshal(first.Body.Bytes(), &failBody); err != nil {
		t.Fatalf("decode failure body: %v", err)
	}
	if failBody["status"] != "fanout_incomplete" {
		t.Errorf("failure status = %v, want fanout_incomplete", failBody["status"])
	}
	if failBody["idempotency_key"] != key {
		t.Errorf("failure idempotency_key = %v, want %q", failBody["idempotency_key"], key)
	}
	if failBody["event_id"] == nil || failBody["event_id"] == "" {
		t.Error("failure body must carry event_id so the caller can inspect state")
	}

	// The event is persisted but not converged.
	event := fx.readEvent(t, key)
	if event["fanout_status"] != delivery.FanoutStatusInProgress {
		t.Errorf("fanout_status = %v, want %s",
			event["fanout_status"], delivery.FanoutStatusInProgress)
	}
	eventID := event["_id"].(bson.ObjectID)
	if got := fx.deliveryCount(t, eventID); got != 0 {
		t.Fatalf("deliveries during outage = %d, want 0", got)
	}

	// The store recovers; the same key must now drive convergence.
	gate.failing.Store(false)

	second := fx.postEvent(key)
	if second.Code != http.StatusOK {
		t.Fatalf("retry after recovery: status = %d, want 200; body=%s",
			second.Code, second.Body.String())
	}

	var okBody map[string]any
	if err := json.Unmarshal(second.Body.Bytes(), &okBody); err != nil {
		t.Fatalf("decode retry body: %v", err)
	}
	if okBody["status"] != "already_accepted" {
		t.Errorf("retry status = %v, want already_accepted", okBody["status"])
	}

	if got := fx.deliveryCount(t, eventID); got != 1 {
		t.Fatalf("deliveries after recovery = %d, want 1", got)
	}

	event = fx.readEvent(t, key)
	if event["fanout_status"] != delivery.FanoutStatusCompleted {
		t.Errorf("fanout_status after recovery = %v, want %s",
			event["fanout_status"], delivery.FanoutStatusCompleted)
	}
	if event["fanout_expected_count"] != int32(1) {
		t.Errorf("fanout_expected_count = %v, want 1", event["fanout_expected_count"])
	}
	// Lifecycle status must not be stuck in the pre-fanout placeholder.
	ds, _ := event["delivery_status"].(string)
	if ds != lifecycle.StatusPending && ds != lifecycle.StatusProcessing {
		t.Errorf("delivery_status = %q, want pending or processing", ds)
	}
}

// TestCreateEventDuplicateKeyBackfillsMissingDeliveries simulates a partial
// fan-out (one delivery missing) and verifies that an idempotent retry
// backfills exactly the missing record instead of reporting blind success.
func TestCreateEventDuplicateKeyBackfillsMissingDeliveries(t *testing.T) {
	fx := newEventsFanoutFixture(t, "relay_events_fanout_backfill")
	fx.seedEndpoint(t)
	fx.seedEndpoint(t)
	fx.registerHandler(t, fx.fanout)

	key := "backfill-key-1"

	first := fx.postEvent(key)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first submit: status = %d, want 202; body=%s",
			first.Code, first.Body.String())
	}

	event := fx.readEvent(t, key)
	eventID := event["_id"].(bson.ObjectID)
	if got := fx.deliveryCount(t, eventID); got != 2 {
		t.Fatalf("deliveries after first submit = %d, want 2", got)
	}

	// Simulate an interrupted fan-out: one delivery lost, event flagged
	// incomplete with diagnostic state.
	if _, err := fx.deliveries.DeleteOne(
		context.Background(),
		bson.M{"event_id": eventID},
	); err != nil {
		t.Fatalf("delete delivery: %v", err)
	}
	if _, err := fx.events.UpdateOne(
		context.Background(),
		bson.M{"_id": eventID},
		bson.M{
			"$set": bson.M{
				"fanout_status":       delivery.FanoutStatusIncomplete,
				"fanout_failed_count": 1,
				"fanout_last_error":   "simulated interruption",
			},
			"$unset": bson.M{"fanout_completed_at": ""},
		},
	); err != nil {
		t.Fatalf("mark incomplete: %v", err)
	}

	retry := fx.postEvent(key)
	if retry.Code != http.StatusOK {
		t.Fatalf("retry: status = %d, want 200; body=%s",
			retry.Code, retry.Body.String())
	}

	if got := fx.deliveryCount(t, eventID); got != 2 {
		t.Fatalf("deliveries after retry = %d, want 2 (missing one backfilled)", got)
	}

	event = fx.readEvent(t, key)
	if event["fanout_status"] != delivery.FanoutStatusCompleted {
		t.Errorf("fanout_status = %v, want %s",
			event["fanout_status"], delivery.FanoutStatusCompleted)
	}
	if _, present := event["fanout_failed_count"]; present {
		t.Error("fanout_failed_count must be cleared once fan-out converges")
	}
	if _, present := event["fanout_last_error"]; present {
		t.Error("fanout_last_error must be cleared once fan-out converges")
	}
}

// TestCreateEventRetryPreservesTerminalDeliveries verifies that the retry
// path never resets an already-delivered record and that the parent
// lifecycle status converges with its children.
func TestCreateEventRetryPreservesTerminalDeliveries(t *testing.T) {
	fx := newEventsFanoutFixture(t, "relay_events_retry_terminal")
	fx.seedEndpoint(t)
	fx.registerHandler(t, fx.fanout)

	key := "terminal-key-1"

	first := fx.postEvent(key)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first submit: status = %d, want 202; body=%s",
			first.Code, first.Body.String())
	}

	event := fx.readEvent(t, key)
	eventID := event["_id"].(bson.ObjectID)

	// The worker delivers, then the process crashes before the parent
	// fan-out state is reconciled.
	now := time.Now().UTC()
	if _, err := fx.deliveries.UpdateOne(
		context.Background(),
		bson.M{"event_id": eventID},
		bson.M{"$set": bson.M{
			"status":       delivery.StatusDelivered,
			"attempts":     1,
			"delivered_at": now,
		}},
	); err != nil {
		t.Fatalf("mark delivered: %v", err)
	}
	if _, err := fx.events.UpdateOne(
		context.Background(),
		bson.M{"_id": eventID},
		bson.M{"$set": bson.M{"fanout_status": delivery.FanoutStatusIncomplete}},
	); err != nil {
		t.Fatalf("mark incomplete: %v", err)
	}

	retry := fx.postEvent(key)
	if retry.Code != http.StatusOK {
		t.Fatalf("retry: status = %d, want 200; body=%s",
			retry.Code, retry.Body.String())
	}

	var child bson.M
	if err := fx.deliveries.FindOne(
		context.Background(),
		bson.M{"event_id": eventID},
	).Decode(&child); err != nil {
		t.Fatalf("read delivery: %v", err)
	}
	if child["status"] != delivery.StatusDelivered {
		t.Errorf("delivery status = %v, want delivered (terminal state must survive retry)",
			child["status"])
	}
	if got, _ := child["attempts"].(int32); got != 1 {
		t.Errorf("delivery attempts = %v, want 1 (must not be reset)", got)
	}

	event = fx.readEvent(t, key)
	if event["delivery_status"] != lifecycle.StatusDelivered {
		t.Errorf("delivery_status = %v, want delivered (parent must converge with child)",
			event["delivery_status"])
	}
}

// TestCreateEventConcurrentSameKeyConverges fires concurrent submissions
// with one Idempotency-Key while a reconciler-style fan-out runs in
// parallel. Exactly one event and one delivery per endpoint may survive,
// every response must be a definitive success, and a final retry must be a
// clean already_accepted.
func TestCreateEventConcurrentSameKeyConverges(t *testing.T) {
	fx := newEventsFanoutFixture(t, "relay_events_concurrent_key")
	fx.seedEndpoint(t)
	fx.seedEndpoint(t)
	fx.registerHandler(t, fx.fanout)

	key := "concurrent-key-1"
	const submitters = 8

	// Reconciler stand-in: as soon as the event exists, re-run fan-out
	// repeatedly until told to stop.
	stopReconciler := make(chan struct{})
	var reconcilerWg sync.WaitGroup
	reconcilerWg.Add(1)
	go func() {
		defer reconcilerWg.Done()
		for {
			select {
			case <-stopReconciler:
				return
			default:
			}
			var evt bson.M
			err := fx.events.FindOne(
				context.Background(),
				bson.M{"tenant_id": testTenantID, "idempotency_key": key},
			).Decode(&evt)
			if err != nil {
				time.Sleep(5 * time.Millisecond)
				continue
			}
			_ = fx.fanout.CreateDeliveries(
				context.Background(),
				tenant.TenantID(testTenantID),
				evt["_id"].(bson.ObjectID),
				"billing",
				"invoice.paid",
			)
		}
	}()

	codes := make(chan int, submitters)
	var wg sync.WaitGroup
	for i := 0; i < submitters; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes <- fx.postEvent(key).Code
		}()
	}
	wg.Wait()
	close(codes)

	for code := range codes {
		if code != http.StatusAccepted && code != http.StatusOK {
			t.Errorf("concurrent submit: status = %d, want 202 or 200 "+
				"(no false success, no spurious failure)", code)
		}
	}

	close(stopReconciler)
	reconcilerWg.Wait()

	eventCount, err := fx.events.CountDocuments(
		context.Background(),
		bson.M{"tenant_id": testTenantID, "idempotency_key": key},
	)
	if err != nil {
		t.Fatalf("count events: %v", err)
	}
	if eventCount != 1 {
		t.Fatalf("events with key = %d, want exactly 1", eventCount)
	}

	event := fx.readEvent(t, key)
	eventID := event["_id"].(bson.ObjectID)

	if got := fx.deliveryCount(t, eventID); got != 2 {
		t.Fatalf("deliveries = %d, want 2 (one per endpoint)", got)
	}

	var distinct []bson.ObjectID
	if err := fx.deliveries.Distinct(
		context.Background(),
		"endpoint_id",
		bson.M{"event_id": eventID},
	).Decode(&distinct); err != nil {
		t.Fatalf("distinct endpoint ids: %v", err)
	}
	if len(distinct) != 2 {
		t.Errorf("distinct (event, endpoint) pairs = %d, want 2", len(distinct))
	}

	if event["fanout_status"] != delivery.FanoutStatusCompleted {
		t.Errorf("fanout_status = %v, want %s (must converge to a single result)",
			event["fanout_status"], delivery.FanoutStatusCompleted)
	}

	// A settled event answers retries with a plain already_accepted.
	final := fx.postEvent(key)
	if final.Code != http.StatusOK {
		t.Fatalf("final retry: status = %d, want 200; body=%s",
			final.Code, final.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(final.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode final retry body: %v", err)
	}
	if body["status"] != "already_accepted" {
		t.Errorf("final retry status = %v, want already_accepted", body["status"])
	}
}
