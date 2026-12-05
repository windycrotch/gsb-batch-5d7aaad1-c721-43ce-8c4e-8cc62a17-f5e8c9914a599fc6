package services

import (
	"database/sql"
	"log/slog"
	"time"

	"middle-monitor/backend/models"
)

// deliveryDB is where webhook deliveries are recorded. It is set once at boot;
// a process that never sets it (a test, a worker built without it) still
// delivers webhooks, it simply keeps no log.
var deliveryDB *sql.DB

// SetDeliveryStore wires the delivery log to the database.
func SetDeliveryStore(db *sql.DB) {
	deliveryDB = db
}

// WebhookDelivery is one recorded delivery, as the API returns it.
type WebhookDelivery struct {
	ID           int64   `json:"id"`
	ChannelID    int64   `json:"channel_id"`
	EventID      string  `json:"event_id"`
	EventType    string  `json:"event_type"`
	DedupKey     *string `json:"dedup_key,omitempty"`
	URL          string  `json:"url"`
	StatusCode   *int    `json:"status_code,omitempty"`
	Attempts     int     `json:"attempts"`
	ResponseBody *string `json:"response_body,omitempty"`
	Error        *string `json:"error,omitempty"`
	Succeeded    bool    `json:"succeeded"`
	// Status is the three-state lifecycle the UI and the replay endpoint use:
	// "sending", "succeeded" or "failed" (failed is replayable).
	Status         string     `json:"status"`
	RequestBody    string     `json:"request_body"`
	CreatedAt      time.Time  `json:"created_at"`
	CompletedAt    *time.Time `json:"completed_at,omitempty"`
	OrganizationID int64      `json:"-"`
}

func truncate(value string, max int) string {
	if len(value) <= max {
		return value
	}
	return value[:max]
}

func nullString(value string) interface{} {
	if value == "" {
		return nil
	}
	return value
}

// attemptStatusCode maps a finished attempt onto a nullable SQL value.
func attemptStatusCode(attempt webhookAttempt) interface{} {
	if attempt.Err == nil {
		return attempt.StatusCode
	}
	return nil
}

func attemptErrorText(attempt webhookAttempt) interface{} {
	if attempt.Err != nil {
		return truncate(attempt.Err.Error(), maxResponseBodyRecorded)
	}
	return nil
}

// attemptStatus decides the lifecycle status of a finished attempt.
func attemptStatus(attempt webhookAttempt) string {
	if attempt.ok() {
		return DeliveryStatusSucceeded
	}
	if attempt.permanent() {
		// A permanent 4xx still terminates the row; it is marked failed so the
		// operator can replay it after fixing the receiver or the payload.
		return DeliveryStatusFailed
	}
	return DeliveryStatusSending
}

// openDelivery inserts the delivery row before the first POST, in the "sending"
// state. Recording up front means a shutdown during the network round-trip
// leaves a row the drain can close as failed and replayable. Returns 0 when no
// store is wired.
func openDelivery(channel models.NotificationChannel, event NotificationEvent, url string, body []byte) int64 {
	if deliveryDB == nil {
		return 0
	}

	var id int64
	err := deliveryDB.QueryRow(
		`INSERT INTO webhook_deliveries
		   (organization_id, channel_id, event_id, event_type, dedup_key, url,
		    request_body, status_code, attempts, response_body, error, succeeded, status,
		    completed_at, last_attempt_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,NULL,0,NULL,NULL,FALSE,$8,NULL,NOW())
		 RETURNING id`,
		channel.OrganizationID, channel.ID, event.EventID, event.Event,
		nullString(event.DedupKey), url, string(body), DeliveryStatusSending,
	).Scan(&id)
	if err != nil {
		slog.Error("failed to open webhook delivery", "channel_id", channel.ID, "error", err)
		return 0
	}
	return id
}

// recordDelivery writes a finished first attempt. It is used by paths that
// cannot pre-open a row (the replay endpoint, which reuses an existing row
// instead, and recovery). New sends go through openDelivery + updateDelivery.
func recordDelivery(channel models.NotificationChannel, event NotificationEvent, url string, body []byte, attempt webhookAttempt, attempts int) int64 {
	if deliveryDB == nil {
		return 0
	}

	completedAt := interface{}(nil)
	if attempt.ok() || attempt.permanent() {
		completedAt = time.Now().UTC()
	}

	var id int64
	err := deliveryDB.QueryRow(
		`INSERT INTO webhook_deliveries
		   (organization_id, channel_id, event_id, event_type, dedup_key, url,
		    request_body, status_code, attempts, response_body, error, succeeded, status,
		    completed_at, last_attempt_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,NOW()) RETURNING id`,
		channel.OrganizationID, channel.ID, event.EventID, event.Event, nullString(event.DedupKey), url,
		string(body), attemptStatusCode(attempt), attempts,
		nullString(truncate(attempt.Response, maxResponseBodyRecorded)),
		attemptErrorText(attempt), attempt.ok(), attemptStatus(attempt), completedAt,
	).Scan(&id)
	if err != nil {
		slog.Error("failed to record webhook delivery", "channel_id", channel.ID, "error", err)
		return 0
	}
	return id
}

// updateDelivery folds an attempt into the row of the delivery it belongs to, so
// the log reads one line per event with an attempt count.
//
// The status='sending' guard matters during a drain: an HTTP request whose
// context was canceled can still write its result after the drain sweep has
// closed the row as failed. The guard makes that late write a no-op instead of
// resurrecting a terminal, replayable row back into "sending".
func updateDelivery(deliveryID int64, attempt webhookAttempt, attempts int) {
	if deliveryDB == nil || deliveryID == 0 {
		return
	}

	completedAt := interface{}(nil)
	if attempt.ok() || attempt.permanent() {
		completedAt = time.Now().UTC()
	}

	_, err := deliveryDB.Exec(
		`UPDATE webhook_deliveries
		    SET status_code=$1, attempts=$2, response_body=$3, error=$4, succeeded=$5,
		        status=$6, completed_at=COALESCE(completed_at, $7), last_attempt_at=NOW()
		  WHERE id=$8 AND status=$9`,
		attemptStatusCode(attempt), attempts,
		nullString(truncate(attempt.Response, maxResponseBodyRecorded)),
		attemptErrorText(attempt), attempt.ok(), attemptStatus(attempt), completedAt,
		deliveryID, DeliveryStatusSending)
	if err != nil {
		slog.Error("failed to update webhook delivery", "delivery_id", deliveryID, "error", err)
	}
}

// ListDeliveries returns the recent deliveries of one channel, newest first.
func ListDeliveries(db *sql.DB, orgID, channelID int64, limit, offset int) ([]WebhookDelivery, int, error) {
	var total int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM webhook_deliveries WHERE organization_id=$1 AND channel_id=$2`,
		orgID, channelID).Scan(&total); err != nil {
		return nil, 0, err
	}

	rows, err := db.Query(
		`SELECT id, channel_id, event_id, event_type, dedup_key, url, status_code, attempts,
		        response_body, error, succeeded, status, request_body, created_at, completed_at
		   FROM webhook_deliveries
		  WHERE organization_id=$1 AND channel_id=$2
		  ORDER BY created_at DESC, id DESC
		  LIMIT $3 OFFSET $4`, orgID, channelID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	deliveries := []WebhookDelivery{}
	for rows.Next() {
		var d WebhookDelivery
		var statusCode sql.NullInt64
		var dedupKey, responseBody, errText sql.NullString
		var completedAt sql.NullTime
		if err := rows.Scan(&d.ID, &d.ChannelID, &d.EventID, &d.EventType, &dedupKey, &d.URL,
			&statusCode, &d.Attempts, &responseBody, &errText, &d.Succeeded, &d.Status,
			&d.RequestBody, &d.CreatedAt, &completedAt); err != nil {
			return nil, 0, err
		}
		if statusCode.Valid {
			code := int(statusCode.Int64)
			d.StatusCode = &code
		}
		if dedupKey.Valid {
			d.DedupKey = &dedupKey.String
		}
		if responseBody.Valid {
			d.ResponseBody = &responseBody.String
		}
		if errText.Valid {
			d.Error = &errText.String
		}
		if completedAt.Valid {
			t := completedAt.Time
			d.CompletedAt = &t
		}
		deliveries = append(deliveries, d)
	}
	return deliveries, total, rows.Err()
}

// ReplayDelivery re-sends the exact body that was sent the first time,
// re-signed with a fresh timestamp, and folds the outcome back into the same
// delivery row instead of creating a new one.
//
// Replay is only valid on the failed terminal state. A succeeded row or a row
// still being sent returns a conflict, so the delivery list can never grow
// duplicate sends through the replay entry point. The claim is an atomic
// conditional UPDATE, so two concurrent replays of the same row result in
// exactly one actual send.
func ReplayDelivery(db *sql.DB, orgID, channelID, deliveryID int64) (*WebhookDelivery, error) {
	var body, eventID, eventType, url, status string
	var dedupKey sql.NullString
	err := db.QueryRow(
		`SELECT request_body, event_id, event_type, dedup_key, url, status
		   FROM webhook_deliveries
		  WHERE id=$1 AND organization_id=$2 AND channel_id=$3`,
		deliveryID, orgID, channelID).Scan(&body, &eventID, &eventType, &dedupKey, &url, &status)
	if err == sql.ErrNoRows {
		return nil, ErrDeliveryNotFound
	}
	if err != nil {
		return nil, err
	}
	if status == DeliveryStatusSucceeded {
		return nil, ErrDeliveryNotReplayable
	}
	if status == DeliveryStatusSending {
		return nil, ErrDeliveryReplayInProgress
	}

	// Atomic claim first, before any channel lookup or HTTP work: only one
	// caller can move the row out of "failed". A second concurrent replay gets
	// zero affected rows and returns ErrDeliveryReplayInProgress without ever
	// touching the channel or the receiver, so exactly one POST is sent.
	result, err := db.Exec(
		`UPDATE webhook_deliveries
		    SET status=$1, succeeded=FALSE, completed_at=NULL, last_attempt_at=NOW()
		  WHERE id=$2 AND organization_id=$3 AND channel_id=$4 AND status=$5`,
		DeliveryStatusSending, deliveryID, orgID, channelID, DeliveryStatusFailed)
	if err != nil {
		return nil, err
	}
	claimed, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if claimed == 0 {
		return nil, ErrDeliveryReplayInProgress
	}

	// The claim is held; only the winning caller reaches the channel lookup.
	channels, err := NewAlertService(db).GetChannelsByIDs([]int64{channelID}, orgID)
	if err != nil {
		return nil, err
	}
	if len(channels) == 0 {
		return nil, ErrChannelNotFound
	}
	channel := channels[0]
	settings, err := readWebhookSettings(channel)
	if err != nil {
		return nil, err
	}

	// The stored body is replayed byte for byte, but re-signed: the signature
	// covers a fresh timestamp, so a receiver rejecting replays still accepts it.
	attempt := postWebhook(settings, []byte(body))
	applyReplayAttempt(db, deliveryID, attempt)

	replayed, _, err := ListDeliveries(db, orgID, channelID, 1, 0)
	if err != nil || len(replayed) == 0 {
		return nil, attemptError(attempt)
	}
	if replayed[0].ID != deliveryID {
		return nil, attemptError(attempt)
	}
	return &replayed[0], nil
}

// applyReplayAttempt writes the replay's outcome back onto the claimed row. A
// transient failure leaves it in "sending" only while an in-process retry can
// still run; otherwise it returns to "failed", still replayable.
func applyReplayAttempt(db *sql.DB, deliveryID int64, attempt webhookAttempt) {
	if attempt.ok() || attempt.permanent() {
		completedAt := time.Now().UTC()
		_, err := db.Exec(
			`UPDATE webhook_deliveries
			    SET status_code=$1, attempts=attempts+1, response_body=$2, error=$3,
			        succeeded=$4, status=$5, completed_at=$6, last_attempt_at=NOW()
			  WHERE id=$7`,
			attemptStatusCode(attempt), nullString(truncate(attempt.Response, maxResponseBodyRecorded)),
			attemptErrorText(attempt), attempt.ok(), attemptStatus(attempt), completedAt, deliveryID)
		if err != nil {
			slog.Error("failed to record replay outcome", "delivery_id", deliveryID, "error", err)
		}
		return
	}

	// Transient failure: keep it replayable. No background retry is started from
	// an interactive replay, so the row goes straight back to the failed state
	// with the fresh error visible.
	_, err := db.Exec(
		`UPDATE webhook_deliveries
		    SET status_code=$1, attempts=attempts+1, response_body=$2, error=$3,
		        succeeded=FALSE, status=$4, completed_at=NOW(), last_attempt_at=NOW()
		  WHERE id=$5`,
		attemptStatusCode(attempt), nullString(truncate(attempt.Response, maxResponseBodyRecorded)),
		attemptErrorText(attempt), DeliveryStatusFailed, deliveryID)
	if err != nil {
		slog.Error("failed to record replay outcome", "delivery_id", deliveryID, "error", err)
	}
}
