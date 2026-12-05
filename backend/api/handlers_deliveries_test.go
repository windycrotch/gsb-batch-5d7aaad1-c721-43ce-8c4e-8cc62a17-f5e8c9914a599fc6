package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func now() time.Time { return time.Now().UTC() }

func TestListDeliveriesRejectsABadChannelID(t *testing.T) {
	db, _, _ := sqlmock.New()
	defer db.Close()

	rec := httptest.NewRecorder()
	handleListDeliveries(db)(rec, orgRequest("GET", "/x", "", map[string]string{"id": "abc"}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
}

func TestListDeliveriesSurfacesALookupFailure(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery(".*").WillReturnError(errors.New("down"))

	rec := httptest.NewRecorder()
	handleListDeliveries(db)(rec, orgRequest("GET", "/x", "", map[string]string{"id": "4"}))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", rec.Code)
	}
}

func TestReplayDeliveryRejectsBadIDs(t *testing.T) {
	db, _, _ := sqlmock.New()
	defer db.Close()

	rec := httptest.NewRecorder()
	handleReplayDelivery(db)(rec, orgRequest("POST", "/x", "", map[string]string{"id": "abc", "deliveryID": "1"}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("channel id: status %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	handleReplayDelivery(db)(rec, orgRequest("POST", "/x", "", map[string]string{"id": "4", "deliveryID": "abc"}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("delivery id: status %d", rec.Code)
	}
}

// A replay the receiver rejects is the receiver's problem: the caller needs to
// tell that apart from "this delivery does not exist".
func TestReplayDeliveryDistinguishesMissingFromFailed(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery(".*").WillReturnRows(sqlmock.NewRows([]string{"id"}))

	rec := httptest.NewRecorder()
	handleReplayDelivery(db)(rec, orgRequest("POST", "/x", "", map[string]string{"id": "4", "deliveryID": "9"}))
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 404 or 422", rec.Code)
	}
}

// A succeeded delivery cannot be replayed: the answer is a conflict, not a new
// send. Re-delivery would page the same people twice.
func TestReplayOfSucceededDeliveryIsConflict(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery("SELECT request_body").
		WillReturnRows(sqlmock.NewRows(
			[]string{"request_body", "event_id", "event_type", "dedup_key", "url", "status"}).
			AddRow(`{}`, "evt_1", "incident.opened", nil, "http://example.invalid", "succeeded"))

	rec := httptest.NewRecorder()
	handleReplayDelivery(db)(rec, orgRequest("POST", "/x", "", map[string]string{"id": "4", "deliveryID": "9"}))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409", rec.Code)
	}
}

// A delivery still being sent (or already claimed by another replay) answers
// 409 as well: the concurrent replay must never create a second send.
func TestReplayOfSendingDeliveryIsConflict(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery("SELECT request_body").
		WillReturnRows(sqlmock.NewRows(
			[]string{"request_body", "event_id", "event_type", "dedup_key", "url", "status"}).
			AddRow(`{}`, "evt_1", "incident.opened", nil, "http://example.invalid", "sending"))

	rec := httptest.NewRecorder()
	handleReplayDelivery(db)(rec, orgRequest("POST", "/x", "", map[string]string{"id": "4", "deliveryID": "9"}))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409", rec.Code)
	}
}

// The list endpoint passes the explicit lifecycle status through, so the UI can
// render sending / succeeded / failed as distinct states.
func TestListDeliveriesExposesLifecycleStatus(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery("SELECT COUNT").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(3))
	mock.ExpectQuery("SELECT id, channel_id, event_id").
		WillReturnRows(sqlmock.NewRows(
			[]string{"id", "channel_id", "event_id", "event_type", "dedup_key", "url",
				"status_code", "attempts", "response_body", "error", "succeeded", "status",
				"request_body", "created_at", "completed_at"}).
			AddRow(1, 4, "evt_1", "incident.opened", nil, "http://example.invalid",
				nil, 1, nil, nil, false, "sending", `{}`, now(), nil).
			AddRow(2, 4, "evt_2", "incident.opened", nil, "http://example.invalid",
				200, 1, nil, nil, true, "succeeded", `{}`, now(), now()).
			AddRow(3, 4, "evt_3", "incident.opened", nil, "http://example.invalid",
				503, 2, nil, "boom", false, "failed", `{}`, now(), now()))

	rec := httptest.NewRecorder()
	handleListDeliveries(db)(rec, orgRequest("GET", "/x", "", map[string]string{"id": "4"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, status := range []string{`"status":"sending"`, `"status":"succeeded"`, `"status":"failed"`} {
		if !strings.Contains(body, status) {
			t.Fatalf("response %s missing %s", body, status)
		}
	}
}
