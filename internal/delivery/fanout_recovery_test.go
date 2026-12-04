package delivery

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/rajputomsingh/relay/internal/lifecycle"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// markFanoutIncomplete rewrites the seeded event into the state a crashed or
// partially failed fan-out leaves behind.
func markFanoutIncomplete(t *testing.T, events *mongo.Collection, eventID bson.ObjectID, expected int) {
	t.Helper()

	if _, err := events.UpdateOne(
		context.Background(),
		bson.M{"_id": eventID},
		bson.M{"$set": bson.M{
			"fanout_status":         FanoutStatusIncomplete,
			"fanout_expected_count": expected,
		}},
	); err != nil {
		t.Fatalf("mark fanout incomplete: %v", err)
	}
}

// seedDelivery inserts a delivery record directly, bypassing the fan-out.
func seedDelivery(
	t *testing.T,
	deliveries *mongo.Collection,
	eventID, endpointID bson.ObjectID,
	status string,
	attempts int,
) {
	t.Helper()

	now := time.Now().UTC()
	doc := bson.M{
		"_id":          bson.NewObjectID(),
		"tenant_id":    string(fanoutTestTenant),
		"event_id":     eventID,
		"endpoint_id":  endpointID,
		"status":       status,
		"attempts":     attempts,
		"max_attempts": 3,
		"created_at":   now,
		"updated_at":   now,
	}
	if status == StatusDelivered {
		doc["delivered_at"] = now
	}
	if status == StatusFailed {
		doc["failed_at"] = now
	}

	if _, err := deliveries.InsertOne(context.Background(), doc); err != nil {
		t.Fatalf("seed delivery: %v", err)
	}
}

func readEvent(t *testing.T, events *mongo.Collection, eventID bson.ObjectID) bson.M {
	t.Helper()

	var got bson.M
	if err := events.FindOne(
		context.Background(),
		bson.M{"_id": eventID},
	).Decode(&got); err != nil {
		t.Fatalf("read event: %v", err)
	}
	return got
}

func countDeliveries(t *testing.T, deliveries *mongo.Collection, eventID bson.ObjectID) int64 {
	t.Helper()

	count, err := deliveries.CountDocuments(
		context.Background(),
		bson.M{"event_id": eventID},
	)
	if err != nil {
		t.Fatalf("count deliveries: %v", err)
	}
	return count
}

// TestFanoutBackfillPreservesTerminalDeliveries verifies that a recovery
// fan-out creates only the missing deliveries and never resets a delivery
// that already reached a terminal state.
func TestFanoutBackfillPreservesTerminalDeliveries(t *testing.T) {
	db := newFanoutTestDB(t, "relay_fanout_backfill_terminal")
	ctx := context.Background()

	events := db.Collection("events")
	endpointsCol := db.Collection("endpoints")
	deliveries := db.Collection("deliveries")

	ep1 := seedFanoutEndpoint(t, endpointsCol, "", "")
	ep2 := seedFanoutEndpoint(t, endpointsCol, "", "")

	eventID := bson.NewObjectID()
	seedFanoutEvent(t, events, eventID, "billing", "invoice.paid")
	markFanoutIncomplete(t, events, eventID, 2)

	// ep1 already has a delivered delivery from the interrupted run.
	seedDelivery(t, deliveries, eventID, ep1, StatusDelivered, 1)

	f := NewFanout(events, endpointsCol, deliveries, nil, nil)
	if err := f.CreateDeliveries(ctx, fanoutTestTenant, eventID, "billing", "invoice.paid"); err != nil {
		t.Fatalf("CreateDeliveries: %v", err)
	}

	if got := countDeliveries(t, deliveries, eventID); got != 2 {
		t.Fatalf("deliveries = %d, want 2", got)
	}

	var ep1Delivery bson.M
	if err := deliveries.FindOne(ctx, bson.M{
		"event_id":    eventID,
		"endpoint_id": ep1,
	}).Decode(&ep1Delivery); err != nil {
		t.Fatalf("read ep1 delivery: %v", err)
	}
	if ep1Delivery["status"] != StatusDelivered {
		t.Errorf("ep1 delivery status = %v, want delivered (must not be reset)",
			ep1Delivery["status"])
	}
	if got, _ := ep1Delivery["attempts"].(int32); got != 1 {
		t.Errorf("ep1 delivery attempts = %v, want 1 (must not be reset)", got)
	}
	if _, present := ep1Delivery["delivered_at"]; !present {
		t.Error("ep1 delivery delivered_at must be preserved")
	}

	var ep2Delivery bson.M
	if err := deliveries.FindOne(ctx, bson.M{
		"event_id":    eventID,
		"endpoint_id": ep2,
	}).Decode(&ep2Delivery); err != nil {
		t.Fatalf("read ep2 delivery: %v", err)
	}
	if ep2Delivery["status"] != StatusPending {
		t.Errorf("ep2 delivery status = %v, want pending", ep2Delivery["status"])
	}

	got := readEvent(t, events, eventID)
	if got["fanout_status"] != FanoutStatusCompleted {
		t.Errorf("fanout_status = %v, want %s", got["fanout_status"], FanoutStatusCompleted)
	}
	if got["fanout_expected_count"] != int32(2) {
		t.Errorf("fanout_expected_count = %v, want 2", got["fanout_expected_count"])
	}
	if _, present := got["fanout_completed_at"]; !present {
		t.Error("fanout_completed_at should be set after recovery")
	}
}

// TestFanoutBackfillRespectsCurrentEndpointState verifies that recovery
// fan-out evaluates the endpoints as they are now: disabled endpoints and
// endpoints whose filter does not match get no delivery.
func TestFanoutBackfillRespectsCurrentEndpointState(t *testing.T) {
	db := newFanoutTestDB(t, "relay_fanout_backfill_filters")
	ctx := context.Background()

	events := db.Collection("events")
	endpointsCol := db.Collection("endpoints")
	deliveries := db.Collection("deliveries")

	matching := seedFanoutEndpoint(t, endpointsCol, "", "")
	excluded := seedFanoutEndpoint(t, endpointsCol, "", "order.created")

	// A third endpoint starts enabled, then gets disabled before recovery.
	disabled := seedFanoutEndpoint(t, endpointsCol, "", "")
	if _, err := endpointsCol.UpdateOne(
		ctx,
		bson.M{"_id": disabled},
		bson.M{"$set": bson.M{"enabled": false}},
	); err != nil {
		t.Fatalf("disable endpoint: %v", err)
	}

	eventID := bson.NewObjectID()
	seedFanoutEvent(t, events, eventID, "billing", "invoice.paid")
	markFanoutIncomplete(t, events, eventID, 3)

	f := NewFanout(events, endpointsCol, deliveries, nil, nil)
	if err := f.CreateDeliveries(ctx, fanoutTestTenant, eventID, "billing", "invoice.paid"); err != nil {
		t.Fatalf("CreateDeliveries: %v", err)
	}

	if got := countDeliveries(t, deliveries, eventID); got != 1 {
		t.Fatalf("deliveries = %d, want 1 (only the enabled matching endpoint)", got)
	}

	for _, ep := range []bson.ObjectID{excluded, disabled} {
		count, err := deliveries.CountDocuments(ctx, bson.M{
			"event_id":    eventID,
			"endpoint_id": ep,
		})
		if err != nil {
			t.Fatalf("count deliveries for endpoint %s: %v", ep.Hex(), err)
		}
		if count != 0 {
			t.Errorf("endpoint %s: deliveries = %d, want 0", ep.Hex(), count)
		}
	}

	count, err := deliveries.CountDocuments(ctx, bson.M{
		"event_id":    eventID,
		"endpoint_id": matching,
	})
	if err != nil {
		t.Fatalf("count deliveries for matching endpoint: %v", err)
	}
	if count != 1 {
		t.Errorf("matching endpoint: deliveries = %d, want 1", count)
	}

	got := readEvent(t, events, eventID)
	if got["fanout_status"] != FanoutStatusCompleted {
		t.Errorf("fanout_status = %v, want %s", got["fanout_status"], FanoutStatusCompleted)
	}
	if got["fanout_expected_count"] != int32(1) {
		t.Errorf("fanout_expected_count = %v, want 1 (current eligible set)",
			got["fanout_expected_count"])
	}
}

// TestFanoutConcurrentCreateDeliveriesConverges hammers CreateDeliveries
// from many goroutines — the shape of concurrent idempotent retries racing
// the reconciler — and asserts exactly one delivery per endpoint and a
// single converged fan-out state.
func TestFanoutConcurrentCreateDeliveriesConverges(t *testing.T) {
	db := newFanoutTestDB(t, "relay_fanout_concurrent")
	ctx := context.Background()

	events := db.Collection("events")
	endpointsCol := db.Collection("endpoints")
	deliveries := db.Collection("deliveries")

	// The uniqueness contract relies on the provisioned index.
	if _, err := deliveries.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "event_id", Value: 1},
			{Key: "endpoint_id", Value: 1},
		},
		Options: options.Index().SetUnique(true).SetName("uniq_delivery_event_endpoint"),
	}); err != nil {
		t.Fatalf("create unique index: %v", err)
	}

	const endpointCount = 3
	for i := 0; i < endpointCount; i++ {
		seedFanoutEndpoint(t, endpointsCol, "", "")
	}

	eventID := bson.NewObjectID()
	seedFanoutEvent(t, events, eventID, "billing", "invoice.paid")

	f := NewFanout(events, endpointsCol, deliveries, nil, nil)

	const workers = 8
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- f.CreateDeliveries(
				ctx, fanoutTestTenant, eventID, "billing", "invoice.paid",
			)
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Errorf("concurrent CreateDeliveries returned error: %v", err)
		}
	}

	if got := countDeliveries(t, deliveries, eventID); got != endpointCount {
		t.Fatalf("deliveries = %d, want %d (exactly one per endpoint)",
			got, endpointCount)
	}

	// Distinct (event, endpoint) pairs only.
	var distinct []bson.ObjectID
	if err := deliveries.Distinct(
		ctx, "endpoint_id", bson.M{"event_id": eventID},
	).Decode(&distinct); err != nil {
		t.Fatalf("distinct endpoint ids: %v", err)
	}
	if len(distinct) != endpointCount {
		t.Errorf("distinct endpoints = %d, want %d", len(distinct), endpointCount)
	}

	got := readEvent(t, events, eventID)
	if got["fanout_status"] != FanoutStatusCompleted {
		t.Errorf("fanout_status = %v, want %s (must converge to a single result)",
			got["fanout_status"], FanoutStatusCompleted)
	}
	if got["fanout_expected_count"] != int32(endpointCount) {
		t.Errorf("fanout_expected_count = %v, want %d",
			got["fanout_expected_count"], endpointCount)
	}
}

// TestFanoutIncompleteDiagnosticsAndRecovery forces a per-endpoint upsert
// failure via a rogue unique index, asserts the event keeps an incomplete,
// diagnosable state, then removes the obstruction and verifies recovery
// clears the diagnostics.
func TestFanoutIncompleteDiagnosticsAndRecovery(t *testing.T) {
	db := newFanoutTestDB(t, "relay_fanout_diagnostics")
	ctx := context.Background()

	events := db.Collection("events")
	endpointsCol := db.Collection("endpoints")
	deliveries := db.Collection("deliveries")

	// Rogue index: at most one pending delivery per event. The upsert for
	// the second endpoint then fails with a duplicate key even though no
	// delivery exists for it — the failure path under test.
	if _, err := deliveries.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "event_id", Value: 1},
			{Key: "status", Value: 1},
		},
		Options: options.Index().SetUnique(true).SetName("rogue_event_status"),
	}); err != nil {
		t.Fatalf("create rogue index: %v", err)
	}

	ep1 := seedFanoutEndpoint(t, endpointsCol, "", "")
	seedFanoutEndpoint(t, endpointsCol, "", "")

	eventID := bson.NewObjectID()
	seedFanoutEvent(t, events, eventID, "billing", "invoice.paid")

	// ep1's delivery already exists (pending) from the interrupted run;
	// the rogue index blocks the pending insert for ep2.
	seedDelivery(t, deliveries, eventID, ep1, StatusPending, 0)

	f := NewFanout(events, endpointsCol, deliveries, nil, nil)
	err := f.CreateDeliveries(ctx, fanoutTestTenant, eventID, "billing", "invoice.paid")
	if err == nil {
		t.Fatal("CreateDeliveries should report the incomplete fan-out")
	}

	got := readEvent(t, events, eventID)
	if got["fanout_status"] != FanoutStatusIncomplete {
		t.Errorf("fanout_status = %v, want %s", got["fanout_status"], FanoutStatusIncomplete)
	}
	if got["fanout_failed_count"] != int32(1) {
		t.Errorf("fanout_failed_count = %v, want 1", got["fanout_failed_count"])
	}
	if lastErr, _ := got["fanout_last_error"].(string); lastErr == "" {
		t.Error("fanout_last_error should retain diagnostic information")
	}
	if _, present := got["fanout_completed_at"]; present {
		t.Error("fanout_completed_at must not be set while fan-out is incomplete")
	}
	if got["fanout_expected_count"] != int32(2) {
		t.Errorf("fanout_expected_count = %v, want 2", got["fanout_expected_count"])
	}

	// Recovery: drop the obstruction and re-run.
	if err := deliveries.Indexes().DropOne(ctx, "rogue_event_status"); err != nil {
		t.Fatalf("drop rogue index: %v", err)
	}

	if err := f.CreateDeliveries(ctx, fanoutTestTenant, eventID, "billing", "invoice.paid"); err != nil {
		t.Fatalf("recovery CreateDeliveries: %v", err)
	}

	if got := countDeliveries(t, deliveries, eventID); got != 2 {
		t.Fatalf("deliveries after recovery = %d, want 2", got)
	}

	got = readEvent(t, events, eventID)
	if got["fanout_status"] != FanoutStatusCompleted {
		t.Errorf("fanout_status after recovery = %v, want %s",
			got["fanout_status"], FanoutStatusCompleted)
	}
	if _, present := got["fanout_failed_count"]; present {
		t.Error("fanout_failed_count must be cleared after recovery")
	}
	if _, present := got["fanout_last_error"]; present {
		t.Error("fanout_last_error must be cleared after recovery")
	}
	if _, present := got["fanout_completed_at"]; !present {
		t.Error("fanout_completed_at should be set after recovery")
	}
}

// TestFanoutBackfillAggregatesParentStatus verifies that once the fan-out
// converges, the parent lifecycle status is recomputed from the actual
// delivery records rather than left in a stale intermediate state.
func TestFanoutBackfillAggregatesParentStatus(t *testing.T) {
	db := newFanoutTestDB(t, "relay_fanout_backfill_aggregate")
	ctx := context.Background()

	events := db.Collection("events")
	endpointsCol := db.Collection("endpoints")
	deliveries := db.Collection("deliveries")

	ep1 := seedFanoutEndpoint(t, endpointsCol, "", "")
	ep2 := seedFanoutEndpoint(t, endpointsCol, "", "")

	eventID := bson.NewObjectID()
	seedFanoutEvent(t, events, eventID, "billing", "invoice.paid")
	markFanoutIncomplete(t, events, eventID, 2)

	// ep1 already delivered; ep2's delivery is missing entirely.
	seedDelivery(t, deliveries, eventID, ep1, StatusDelivered, 1)

	aggregator := lifecycle.NewAggregator(events, deliveries)
	f := NewFanout(events, endpointsCol, deliveries, aggregator, nil)

	if err := f.CreateDeliveries(ctx, fanoutTestTenant, eventID, "billing", "invoice.paid"); err != nil {
		t.Fatalf("CreateDeliveries: %v", err)
	}

	got := readEvent(t, events, eventID)
	if got["delivery_status"] != lifecycle.StatusPending {
		t.Errorf("delivery_status = %v, want %s (one child still pending)",
			got["delivery_status"], lifecycle.StatusPending)
	}

	// ep2's delivery succeeds; the next fan-out pass (e.g. an idempotent
	// retry) must move the parent to its terminal state.
	if _, err := deliveries.UpdateOne(
		ctx,
		bson.M{"event_id": eventID, "endpoint_id": ep2},
		bson.M{"$set": bson.M{
			"status":       StatusDelivered,
			"delivered_at": time.Now().UTC(),
		}},
	); err != nil {
		t.Fatalf("mark ep2 delivered: %v", err)
	}

	if err := f.CreateDeliveries(ctx, fanoutTestTenant, eventID, "billing", "invoice.paid"); err != nil {
		t.Fatalf("second CreateDeliveries: %v", err)
	}

	got = readEvent(t, events, eventID)
	if got["delivery_status"] != lifecycle.StatusDelivered {
		t.Errorf("delivery_status = %v, want %s (all children delivered)",
			got["delivery_status"], lifecycle.StatusDelivered)
	}
}
