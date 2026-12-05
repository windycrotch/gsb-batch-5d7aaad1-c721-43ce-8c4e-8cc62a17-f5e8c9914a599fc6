package services

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// slowReceiver answers every request after the given delay. It models a slow
// but answering channel: the drain must wait for it inside the deadline.
func slowReceiver(t *testing.T, delay time.Duration, status int) (*httptest.Server, func() int) {
	t.Helper()
	resetDeliveryDrain()
	var mu sync.Mutex
	hits := 0

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()

		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)

	return server, func() int {
		mu.Lock()
		defer mu.Unlock()
		return hits
	}
}

// hangingReceiver never answers until the test releases it. It models a channel
// that hangs forever. The release channel (rather than relying on the server
// request context noticing the client's canceled connection) keeps
// httptest.Server.Close deterministic across platforms: cleanup releases the
// handler before closing the server, so no active connection is left behind.
func hangingReceiver(t *testing.T) (*httptest.Server, func() int, func()) {
	t.Helper()
	resetDeliveryDrain()
	var mu sync.Mutex
	hits := 0
	release := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	// LIFO cleanup: unblock the handler before the server waits for its
	// connections to go quiet. A sync.Once makes an explicit early release safe
	// alongside this deferred one.
	var releaseOnce sync.Once
	releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(server.Close)
	t.Cleanup(releaseNow)

	hitsFn := func() int {
		mu.Lock()
		defer mu.Unlock()
		return hits
	}
	return server, hitsFn, releaseNow
}

// expectOpenDelivery is the INSERT openDelivery runs before the first POST.
func expectOpenDelivery(mock sqlmock.Sqlmock, id int64) {
	mock.ExpectQuery("INSERT INTO webhook_deliveries").
		WithArgs(
			int64(1), int64(7), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			sqlmock.AnyArg(), sqlmock.AnyArg(), DeliveryStatusSending,
		).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(id))
}

func expectDeliveryUpdate(mock sqlmock.Sqlmock) {
	mock.ExpectExec("UPDATE webhook_deliveries").
		WillReturnResult(sqlmock.NewResult(0, 1))
}

// expectSweepFindsOpenRows mocks the end-of-drain sweep listing the rows still
// in "sending", followed by one closing UPDATE per id.
func expectSweepFindsOpenRows(mock sqlmock.Sqlmock, ids ...int64) {
	rows := sqlmock.NewRows([]string{"id"})
	for _, id := range ids {
		rows.AddRow(id)
	}
	mock.ExpectQuery("SELECT id FROM webhook_deliveries").
		WillReturnRows(rows)
	for range ids {
		expectDeliveryUpdate(mock)
	}
}

// expectSweepFindsNothing mocks a sweep with no open rows left (all sends
// finished inside the deadline).
func expectSweepFindsNothing(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("SELECT id FROM webhook_deliveries").
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
}

// TestDrainWaitsForInFlightThenCompletes: a slow but answering channel must be
// awaited within the deadline and finish as a successful delivery, not a
// failure. This is the "normal completion" acceptance case.
func TestDrainWaitsForInFlightThenCompletes(t *testing.T) {
	t.Cleanup(resetDeliveryDrain)
	db, mock := newDB(t)
	deliveryDB = db
	t.Cleanup(func() { deliveryDB = nil })

	// The receiver takes 80ms; the drain allows 2s, so the send completes.
	server, hits := slowReceiver(t, 80*time.Millisecond, http.StatusOK)
	channel := webhookChannel(server.URL, nil)
	mock.MatchExpectationsInOrder(false)

	expectOpenDelivery(mock, 101)
	expectDeliveryUpdate(mock) // the successful attempt update
	expectSweepFindsNothing(mock)

	sendErr := make(chan error, 1)
	go func() {
		sendErr <- sendWebhookEvent(channel, sampleIncidentEvent())
	}()

	// Let the POST leave the building before the drain starts, so it is
	// genuinely in flight when admission closes.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && hits() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if hits() != 1 {
		t.Fatalf("receiver got %d requests, want 1 in flight", hits())
	}

	report := DrainPendingDeliveries(2 * time.Second)

	select {
	case err := <-sendErr:
		if err != nil {
			t.Fatalf("the in-flight send should succeed, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the in-flight send never returned")
	}

	if report.TimedOut {
		t.Fatalf("drain timed out even though the channel answered: %+v", report)
	}
	if report.Interrupted != 0 {
		t.Fatalf("interrupted %d deliveries, want 0", report.Interrupted)
	}
	if report.Elapsed >= 2*time.Second {
		t.Fatalf("drain took %s, it should return as soon as the send finishes", report.Elapsed)
	}
	if hits() != 1 {
		t.Fatalf("receiver got %d requests, want exactly 1", hits())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// TestDrainTimesOutOnANeverAnsweringChannel: a receiver that never returns must
// not hold the process hostage. At the deadline its row is closed as failed,
// carrying a reason, and stays replayable after restart.
func TestDrainTimesOutOnANeverAnsweringChannel(t *testing.T) {
	t.Cleanup(resetDeliveryDrain)
	db, mock := newDB(t)
	deliveryDB = db
	t.Cleanup(func() { deliveryDB = nil })

	server, hits, release := hangingReceiver(t) // never answers until released
	channel := webhookChannel(server.URL, nil)
	mock.MatchExpectationsInOrder(false)

	expectOpenDelivery(mock, 202)
	// The canceled request writes its attempt (guarded, no-op if the sweep ran
	// first) and the drain sweep finds the still-open row and closes it as
	// failed. The two updates can land in either order, hence unordered.
	expectDeliveryUpdate(mock)
	expectSweepFindsOpenRows(mock, 202)

	sendErr := make(chan error, 1)
	go func() {
		sendErr <- sendWebhookEvent(channel, sampleIncidentEvent())
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && hits() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if hits() != 1 {
		t.Fatalf("receiver got %d requests, want 1 in flight", hits())
	}

	start := time.Now()
	report := DrainPendingDeliveries(300 * time.Millisecond)
	elapsed := time.Since(start)

	if !report.TimedOut {
		t.Fatalf("drain should report a timeout: %+v", report)
	}
	if report.Interrupted != 1 {
		t.Fatalf("interrupted %d deliveries, want 1", report.Interrupted)
	}
	// A bounded shutdown: it must return at (approximately) the deadline, never
	// later than the deadline plus a small scheduling margin.
	if elapsed > 300*time.Millisecond+400*time.Millisecond {
		t.Fatalf("drain took %s, want it bounded by the 300ms timeout", elapsed)
	}

	select {
	case err := <-sendErr:
		if err == nil {
			t.Fatal("the canceled send must return its error to the caller")
		}
	case <-time.After(time.Second):
		t.Fatal("the canceled send never returned")
	}

	if hits() != 1 {
		t.Fatalf("receiver got %d requests, want exactly 1 (no retries during drain)", hits())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}

	// Unblock the parked handler only after every assertion has run; the
	// deferred test cleanup would close it too, but doing it here lets the
	// HTTP connection return cleanly without racing the server shutdown.
	release()
}

// TestDrainRejectsNewGroupsAndNewDeliveries: once draining starts, neither a
// buffered group nor a direct delivery may be admitted. The group already in
// the buffer is flushed; the late one is refused rather than silently dropped.
func TestDrainRejectsNewGroupsAndNewDeliveries(t *testing.T) {
	t.Cleanup(resetDeliveryDrain)
	db, mock := newDB(t)
	deliveryDB = db
	t.Cleanup(func() { deliveryDB = nil })

	server, seen := receiver(t)
	grouped := webhookChannel(server.URL, map[string]interface{}{
		"group_by":   []interface{}{"host_id"},
		"group_wait": float64(3600),
	})
	direct := webhookChannel(server.URL, nil)
	mock.MatchExpectationsInOrder(false)

	// One group is already buffered before the drain begins.
	if err := SendNotificationEvent(grouped, sampleIncidentEvent(), nil); err != nil {
		t.Fatalf("buffer first group: %v", err)
	}
	if len(seen()) != 0 {
		t.Fatal("grouped delivery must wait for group_wait")
	}

	// The flush of the buffered group opens and completes one delivery row;
	// the sweep then finds nothing open.
	expectOpenDelivery(mock, 303)
	expectDeliveryUpdate(mock)
	expectSweepFindsNothing(mock)

	report := DrainPendingDeliveries(time.Second)

	if report.BufferedGroups != 1 {
		t.Fatalf("flushed %d groups, want the 1 buffered group", report.BufferedGroups)
	}
	if len(seen()) != 1 {
		t.Fatalf("the buffered group produced %d POSTs, want 1", len(seen()))
	}

	// After the drain, new work is refused at both admission points.
	if err := SendNotificationEvent(grouped, sampleIncidentEvent(), nil); !errors.Is(err, ErrDraining) {
		t.Fatalf("late grouped send error %v, want ErrDraining", err)
	}
	if err := SendNotificationEvent(direct, sampleIncidentEvent(), nil); !errors.Is(err, ErrDraining) {
		t.Fatalf("late direct send error %v, want ErrDraining", err)
	}
	if len(seen()) != 1 {
		t.Fatal("a refused notification must never reach the receiver")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// TestDrainFlushesGroupsThatFailAreReplayable: a buffered group whose flush
// hits a failing receiver ends with a failed, replayable row with a reason.
func TestDrainFlushedGroupFailureIsRecorded(t *testing.T) {
	t.Cleanup(resetDeliveryDrain)
	db, mock := newDB(t)
	deliveryDB = db
	t.Cleanup(func() { deliveryDB = nil })

	server, seen := receiver(t, http.StatusInternalServerError)
	channel := webhookChannel(server.URL, map[string]interface{}{
		"group_by":   []interface{}{"host_id"},
		"group_wait": float64(3600),
	})
	if err := SendNotificationEvent(channel, sampleIncidentEvent(), nil); err != nil {
		t.Fatalf("buffer group: %v", err)
	}
	mock.MatchExpectationsInOrder(false)

	expectOpenDelivery(mock, 404)
	// The failed attempt update (stays sending) followed by the drain sweep
	// finding that still-open row and closing it as failed, since no retry runs
	// during a drain.
	expectDeliveryUpdate(mock)
	expectSweepFindsOpenRows(mock, 404)

	report := DrainPendingDeliveries(time.Second)

	if len(seen()) != 1 {
		t.Fatalf("the group produced %d POSTs, want 1", len(seen()))
	}
	if report.Interrupted != 1 {
		t.Fatalf("interrupted %d, want the failed flush closed as 1 failed row", report.Interrupted)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// TestDrainInFlightFailureBecomesReplayable: a direct (non-grouped) send whose
// receiver is slow to answer with a failure has its row closed as failed and
// replayable once the drain deadline passes, and is never retried while the
// process is exiting. This is the "slow failure response" acceptance case.
func TestDrainInFlightFailureBecomesReplayable(t *testing.T) {
	t.Cleanup(resetDeliveryDrain)
	db, mock := newDB(t)
	deliveryDB = db
	t.Cleanup(func() { deliveryDB = nil })
	mock.MatchExpectationsInOrder(false)

	// Slow to answer and then fails: the request is guaranteed still in flight
	// when the drain starts, and its 200ms latency exceeds the drain deadline.
	server, hits := slowReceiver(t, 200*time.Millisecond, http.StatusServiceUnavailable)
	channel := webhookChannel(server.URL, nil)

	expectOpenDelivery(mock, 505)
	expectDeliveryUpdate(mock) // the attempt result, guarded
	expectSweepFindsOpenRows(mock, 505)

	sendErr := make(chan error, 1)
	go func() {
		sendErr <- sendWebhookEvent(channel, sampleIncidentEvent())
	}()

	// Wait until the request has actually reached the receiver, so the drain
	// interrupts a genuinely in-flight send rather than refusing a new one.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && hits() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if hits() != 1 {
		t.Fatalf("receiver got %d requests, want 1 in flight", hits())
	}

	start := time.Now()
	report := DrainPendingDeliveries(80 * time.Millisecond)
	elapsed := time.Since(start)

	select {
	case err := <-sendErr:
		if err == nil {
			t.Fatal("a 503 must surface as a send error")
		}
	case <-time.After(time.Second):
		t.Fatal("the failed send never returned")
	}

	if hits() != 1 {
		t.Fatalf("receiver got %d requests, want 1 (no retry during a drain)", hits())
	}
	if report.Interrupted != 1 {
		t.Fatalf("interrupted %d, want the failed row closed as replayable", report.Interrupted)
	}
	if !report.TimedOut {
		t.Fatal("a receiver slower than the drain deadline must make it time out")
	}
	// The bounded deadline must hold regardless of the receiver's latency.
	if elapsed > 80*time.Millisecond+400*time.Millisecond {
		t.Fatalf("drain took %s, want it bounded by the 80ms timeout", elapsed)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// TestDeliveryStatusesAreDistinguished verifies the three-state classification
// the delivery list exposes: sending, succeeded, failed (replayable).
func TestDeliveryStatusesAreDistinguished(t *testing.T) {
	ok := webhookAttempt{StatusCode: http.StatusOK}
	bad := webhookAttempt{StatusCode: http.StatusBadRequest}
	flaky := webhookAttempt{StatusCode: http.StatusBadGateway}

	if attemptStatus(ok) != DeliveryStatusSucceeded {
		t.Fatal("a 2xx attempt must be succeeded")
	}
	if attemptStatus(bad) != DeliveryStatusFailed {
		t.Fatal("a permanent 4xx attempt must close as failed, replayable")
	}
	if attemptStatus(flaky) != DeliveryStatusSending {
		t.Fatal("a transient 5xx attempt stays sending while retries are scheduled")
	}
	if !ok.ok() || bad.ok() {
		t.Fatal("ok() classification is wrong")
	}
	if !bad.permanent() || flaky.permanent() {
		t.Fatal("permanent() classification is wrong")
	}
}

// TestReplayOnlyAppliesToFailedRows: succeeded and sending rows return the
// conflict sentinels rather than creating a new delivery.
func TestReplayOnlyAppliesToFailedRows(t *testing.T) {
	for _, status := range []string{DeliveryStatusSucceeded, DeliveryStatusSending} {
		t.Run(status, func(t *testing.T) {
			db, mock := newDB(t)
			mock.MatchExpectationsInOrder(false)
			mock.ExpectQuery("SELECT request_body").
				WillReturnRows(sqlmock.NewRows(
					[]string{"request_body", "event_id", "event_type", "dedup_key", "url", "status"}).
					AddRow(`{"a":1}`, "evt_1", EventIncidentOpened, nil, "http://example.invalid", status))

			_, err := ReplayDelivery(db, 1, 7, 9)
			switch status {
			case DeliveryStatusSucceeded:
				if !errors.Is(err, ErrDeliveryNotReplayable) {
					t.Fatalf("succeeded row error %v, want ErrDeliveryNotReplayable", err)
				}
			case DeliveryStatusSending:
				if !errors.Is(err, ErrDeliveryReplayInProgress) {
					t.Fatalf("sending row error %v, want ErrDeliveryReplayInProgress", err)
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet sql expectations: %v", err)
			}
		})
	}
}

// TestReplayOfAFailedRowSendsExactlyOnce: the happy replay path reuses the same
// row, claims it atomically, posts once and records the outcome on that row.
func TestReplayOfAFailedRowSendsExactlyOnce(t *testing.T) {
	db, mock := newDB(t)
	server, seen := receiver(t)

	mock.ExpectQuery("SELECT request_body").
		WillReturnRows(sqlmock.NewRows(
			[]string{"request_body", "event_id", "event_type", "dedup_key", "url", "status"}).
			AddRow(`{"text":"redo"}`, "evt_1", EventIncidentOpened, nil, server.URL, DeliveryStatusFailed))
	// Atomic claim before any channel lookup.
	mock.ExpectExec("UPDATE webhook_deliveries").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT id, organization_id, name, type, config").
		WillReturnRows(sqlmock.NewRows(channelColumns).
			AddRow(int64(7), int64(1), "ops", "webhook",
				[]byte(`{"webhook_url":"`+server.URL+`"}`), true, time.Now(), time.Now()))
	// Outcome write.
	mock.ExpectExec("UPDATE webhook_deliveries").
		WillReturnResult(sqlmock.NewResult(0, 1))
	// Read-back for the response.
	mock.ExpectQuery("SELECT COUNT").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("SELECT id, channel_id, event_id").
		WillReturnRows(sqlmock.NewRows(
			[]string{"id", "channel_id", "event_id", "event_type", "dedup_key", "url",
				"status_code", "attempts", "response_body", "error", "succeeded", "status",
				"request_body", "created_at", "completed_at"}).
			AddRow(int64(9), int64(7), "evt_1", EventIncidentOpened, nil, server.URL,
				200, 2, nil, nil, true, DeliveryStatusSucceeded, `{"text":"redo"}`,
				time.Now(), time.Now()))

	delivery, err := ReplayDelivery(db, 1, 7, 9)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if delivery.ID != 9 {
		t.Fatalf("replay created/returned id %d, want the same row 9", delivery.ID)
	}
	if delivery.Status != DeliveryStatusSucceeded {
		t.Fatalf("status %q, want succeeded", delivery.Status)
	}
	if len(seen()) != 1 {
		t.Fatalf("receiver got %d POSTs, want exactly 1", len(seen()))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// TestConcurrentReplayOnlyOneSends: when two replays race, the conditional
// claim means the loser makes zero HTTP calls and gets the in-progress
// conflict. This is the "concurrent replay conflict" acceptance case.
func TestConcurrentReplayOnlyOneSends(t *testing.T) {
	db, mock := newDB(t)
	mock.MatchExpectationsInOrder(false)

	// A receiver that blocks until the test releases it, so both replays are
	// guaranteed to overlap while the first one holds the claim.
	release := make(chan struct{})
	receiverHits := make(chan struct{}, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receiverHits <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	// Both callers read the same failed row.
	for i := 0; i < 2; i++ {
		mock.ExpectQuery("SELECT request_body").
			WillReturnRows(sqlmock.NewRows(
				[]string{"request_body", "event_id", "event_type", "dedup_key", "url", "status"}).
				AddRow(`{"text":"redo"}`, "evt_1", EventIncidentOpened, nil, server.URL, DeliveryStatusFailed))
	}
	// The atomic claim runs before any channel lookup: first wins, the second
	// affects zero rows and returns before touching the receiver.
	mock.ExpectExec("UPDATE webhook_deliveries").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE webhook_deliveries").
		WillReturnResult(sqlmock.NewResult(0, 0))
	// Only the winner reaches the channel lookup.
	mock.ExpectQuery("SELECT id, organization_id, name, type, config").
		WillReturnRows(sqlmock.NewRows(channelColumns).
			AddRow(int64(7), int64(1), "ops", "webhook",
				[]byte(`{"webhook_url":"`+server.URL+`"}`), true, time.Now(), time.Now()))
	// Winner only: outcome write plus the read-back for the response.
	mock.ExpectExec("UPDATE webhook_deliveries").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT COUNT").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("SELECT id, channel_id, event_id").
		WillReturnRows(sqlmock.NewRows(
			[]string{"id", "channel_id", "event_id", "event_type", "dedup_key", "url",
				"status_code", "attempts", "response_body", "error", "succeeded", "status",
				"request_body", "created_at", "completed_at"}).
			AddRow(int64(9), int64(7), "evt_1", EventIncidentOpened, nil, server.URL,
				200, 2, nil, nil, true, DeliveryStatusSucceeded, `{"text":"redo"}`,
				time.Now(), time.Now()))

	errs := make(chan error, 2)
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			_, err := ReplayDelivery(db, 1, 7, 9)
			errs <- err
		}()
	}
	close(start)

	// Wait until the winner's POST is parked in the receiver, which proves the
	// claim was taken before unblocking it.
	select {
	case <-receiverHits:
	case <-time.After(2 * time.Second):
		t.Fatal("the winning replay never reached the receiver")
	}
	close(release)

	var conflict, success int
	for i := 0; i < 2; i++ {
		select {
		case err := <-errs:
			switch {
			case err == nil:
				success++
			case errors.Is(err, ErrDeliveryReplayInProgress):
				conflict++
			default:
				t.Fatalf("unexpected replay error: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("a concurrent replay did not return")
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("got %d successes and %d conflicts, want exactly 1 of each", success, conflict)
	}
	if len(receiverHits) != 0 {
		t.Fatal("the losing replay must not have sent an HTTP request")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// TestReplayUnknownDeliveryIsNotFound keeps the 404 path intact.
func TestReplayUnknownDeliveryIsNotFound(t *testing.T) {
	db, mock := newDB(t)
	mock.ExpectQuery("SELECT request_body").
		WillReturnRows(sqlmock.NewRows(
			[]string{"request_body", "event_id", "event_type", "dedup_key", "url", "status"}))

	if _, err := ReplayDelivery(db, 1, 7, 404); !errors.Is(err, ErrDeliveryNotFound) {
		t.Fatalf("error %v, want ErrDeliveryNotFound", err)
	}
}

// TestDrainAdmissionRejectsAfterSweep: a send attempted while a drain is
// actively sweeping is refused and never opens a row.
func TestDrainAdmissionRejectsAfterSweep(t *testing.T) {
	t.Cleanup(resetDeliveryDrain)
	db, mock := newDB(t)
	deliveryDB = db
	t.Cleanup(func() { deliveryDB = nil })

	DrainPendingDeliveries(100 * time.Millisecond)

	channel := webhookChannel("http://example.invalid", nil)
	err := sendWebhookEvent(channel, sampleIncidentEvent())
	if !errors.Is(err, ErrDraining) {
		t.Fatalf("error %v, want ErrDraining", err)
	}
	// No INSERT may have run: the admission check precedes openDelivery.
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("a refused send must touch no rows: %v", err)
	}
}

// TestDrainBoundedEvenWithNothingInFlight: the drain returns promptly (no
// waiting on an empty registry) and stays within its deadline.
func TestDrainBoundedEvenWithNothingInFlight(t *testing.T) {
	t.Cleanup(resetDeliveryDrain)
	start := time.Now()
	report := DrainPendingDeliveries(time.Second)
	if report.Elapsed > 100*time.Millisecond || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("an empty drain took %s", report.Elapsed)
	}
	if report.TimedOut || report.Interrupted != 0 {
		t.Fatalf("empty drain report unexpected: %+v", report)
	}
}
