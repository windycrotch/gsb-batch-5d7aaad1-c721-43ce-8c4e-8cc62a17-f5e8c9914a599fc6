package services

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"middle-monitor/backend/internal/netguard"
	"middle-monitor/backend/models"
)

const (
	// maxResponseBodyRecorded keeps the delivery log readable: a receiver
	// answering with a page of HTML must not fill the table.
	maxResponseBodyRecorded = 2048
	webhookTimeout          = 10 * time.Second
)

// webhookRetryDelays are the waits before each retry, roughly 15 minutes in
// total. A receiver that is redeploying comes back within that window; one that
// does not is down, and repeating forever would only pile up.
var webhookRetryDelays = []time.Duration{30 * time.Second, 2 * time.Minute, 8 * time.Minute}

// webhookSettings is the delivery configuration of one channel.
type webhookSettings struct {
	// Kind is the channel type: discord and teams get their own payload shape.
	Kind       string
	URL        string
	Secret     string
	Structured bool
	Headers    map[string]string
}

// readWebhookSettings reads the channel config. The payload format defaults to
// the Slack shape: existing receivers parse it and must keep working.
func readWebhookSettings(channel models.NotificationChannel) (webhookSettings, error) {
	url, _ := channel.Config["webhook_url"].(string)
	if url == "" {
		return webhookSettings{}, ErrWebhookURLMissing
	}

	settings := webhookSettings{Kind: channel.Type, URL: url, Headers: map[string]string{}}
	settings.Secret, _ = channel.Config["secret"].(string)

	if format, ok := channel.Config["format"].(string); ok {
		settings.Structured = strings.EqualFold(format, "structured")
	}

	// A receiver behind a gateway needs a header the platform does not know
	// about; without it the only way in is an unauthenticated endpoint.
	if raw, ok := channel.Config["headers"].(map[string]interface{}); ok {
		for key, value := range raw {
			if text, ok := value.(string); ok {
				settings.Headers[key] = text
			}
		}
	}
	return settings, nil
}

// Tones of a human-facing message. Severity is read from the title prefix the
// string callers set; typed callers carry the same prefix.
const (
	toneResolved = "resolved"
	toneWarning  = "warning"
	toneCritical = "critical"
)

func eventTone(event NotificationEvent) string {
	switch {
	case event.Event == EventIncidentResolved || strings.HasPrefix(event.Title, "[RESOLVED]"):
		return toneResolved
	case strings.Contains(strings.ToLower(event.Title), "warning"):
		return toneWarning
	default:
		return toneCritical
	}
}

var slackColors = map[string]string{toneResolved: "#38a169", toneWarning: "#d69e2e", toneCritical: "#e53e3e"}

// slackPayload is the human-facing shape: a title, and an attachment whose
// colour carries the severity.
func slackPayload(event NotificationEvent) map[string]interface{} {
	title := event.Title
	color := slackColors[eventTone(event)]

	return map[string]interface{}{
		"text": title,
		"attachments": []map[string]interface{}{
			{
				"color":  color,
				"text":   event.Message,
				"footer": "Middle Monitor",
				"ts":     fmt.Sprintf("%d", event.OccurredAt.Unix()),
			},
		},
	}
}

func webhookBody(settings webhookSettings, event NotificationEvent) ([]byte, error) {
	switch {
	case settings.Kind == "discord":
		return json.Marshal(discordPayload(event))
	case settings.Kind == "teams":
		return json.Marshal(teamsPayload(event))
	case settings.Structured:
		return json.Marshal(event.structuredPayload())
	}
	return json.Marshal(slackPayload(event))
}

// signWebhook signs the body twice on purpose. X-Middmonitor-Signature is the
// original body-only HMAC, kept so receivers written against it keep verifying.
// X-Middmonitor-Signature-256 covers "<timestamp>.<body>", which is what lets a
// receiver reject a replayed capture: without a timestamp in the signed base,
// resending a captured POST works forever.
func signWebhook(req *http.Request, secret string, body []byte, timestamp time.Time) {
	if secret == "" {
		return
	}
	stamp := strconv.FormatInt(timestamp.Unix(), 10)

	legacy := hmac.New(sha256.New, []byte(secret))
	legacy.Write(body)
	req.Header.Set("X-Middmonitor-Signature", "sha256="+hex.EncodeToString(legacy.Sum(nil)))

	current := hmac.New(sha256.New, []byte(secret))
	current.Write([]byte(stamp))
	current.Write([]byte("."))
	current.Write(body)
	req.Header.Set("X-Middmonitor-Timestamp", stamp)
	req.Header.Set("X-Middmonitor-Signature-256", "sha256="+hex.EncodeToString(current.Sum(nil)))
}

// webhookAttempt is the outcome of one POST.
type webhookAttempt struct {
	StatusCode int
	Response   string
	Err        error
}

// permanent reports whether retrying could ever help. A 4xx other than 429 is
// the receiver saying the request itself is wrong.
func (a webhookAttempt) permanent() bool {
	if a.Err != nil {
		return false
	}
	return a.StatusCode >= 400 && a.StatusCode < 500 && a.StatusCode != http.StatusTooManyRequests
}

func (a webhookAttempt) ok() bool {
	return a.Err == nil && a.StatusCode < 400
}

func postWebhook(settings webhookSettings, body []byte) webhookAttempt {
	return postWebhookContext(currentSendContext(), settings, body)
}

// webhookHTTPClient mirrors netguard.HTTPClient without its top-level Timeout.
// A client-level Timeout wraps the request in a child context that does not
// propagate the drain's cancellation, so the per-attempt bound lives on the
// request context instead: currentSendContext merges it with the drain
// deadline and the earlier of the two interrupts a hung receiver.
//
// The guarded transport is always used: its dial Control is a no-op while
// BLOCK_PRIVATE_TARGETS is off, but constructing the client once means a later
// flip of that flag still takes effect (the guard is evaluated per dial, not at
// client construction).
var webhookHTTPClient = &http.Client{Transport: netguard.GuardedTransport()}

func httpClientForWebhook() *http.Client {
	return webhookHTTPClient
}

// postWebhookContext performs one POST. The context lets the shutdown drain
// cancel a request to a receiver that never answers, instead of waiting out
// the full HTTP timeout while the process is meant to be exiting.
func postWebhookContext(ctx context.Context, settings webhookSettings, body []byte) webhookAttempt {
	// The per-attempt timeout rides the request context rather than the client,
	// so the drain's deadline can cancel an in-flight request as well.
	ctx, cancel := context.WithTimeout(ctx, webhookTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "POST", settings.URL, bytes.NewReader(body))
	if err != nil {
		return webhookAttempt{Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	for key, value := range settings.Headers {
		req.Header.Set(key, value)
	}
	signWebhook(req, settings.Secret, body, time.Now().UTC())

	resp, err := httpClientForWebhook().Do(req)
	if errors.Is(err, netguard.ErrPrivateTarget) {
		// The delivery log is shown to the org: keep the resolved address out of it.
		return webhookAttempt{Err: netguard.ErrPrivateTarget}
	}
	if err != nil {
		return webhookAttempt{Err: err}
	}
	defer resp.Body.Close()

	response, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyRecorded))
	return webhookAttempt{StatusCode: resp.StatusCode, Response: string(response)}
}

// sendWebhookEvent delivers one event on a webhook-family channel. The first
// attempt is synchronous so the caller (and the channel test endpoint) learns
// the outcome; the retries run in the background with a growing backoff. It is
// the admission boundary: once the drain started, new sends are refused.
func sendWebhookEvent(channel models.NotificationChannel, event NotificationEvent) error {
	if draining() {
		return ErrDraining
	}

	settings, body, err := prepareWebhookSend(channel, event)
	if err != nil {
		return err
	}

	// The delivery row is opened before the POST: a shutdown landing during the
	// network round-trip then has a "sending" row it can close as failed and
	// replayable, instead of an alert that left no trace at all.
	deliveryID := openDelivery(channel, event, settings.URL, body)
	if deliveryID != 0 && !admitDelivery(deliveryID) {
		// The drain started between the check and the insert. Close the row we
		// just opened so it stays replayable instead of dangling, and stand down.
		closeInterruptedDelivery(deliveryID, "interrupted by shutdown before the first attempt was sent")
		return ErrDraining
	}
	defer func() {
		if deliveryID != 0 {
			finishDelivery(deliveryID)
		}
	}()

	return runWebhookSend(channel, settings, body, deliveryID)
}

// sendWebhookEventDrainFlush is the drain's group-flush entry point. The drain
// has already reserved (and will release) the registry slot, so unlike the
// normal admitted path this one does not register or finish a slot of its own.
// The delivery row is still opened before the POST so the sweep can close it as
// failed and replayable if the deadline interrupts the send.
func sendWebhookEventDrainFlush(channel models.NotificationChannel, event NotificationEvent) error {
	settings, body, err := prepareWebhookSend(channel, event)
	if err != nil {
		return err
	}
	deliveryID := openDelivery(channel, event, settings.URL, body)
	return runWebhookSend(channel, settings, body, deliveryID)
}

// prepareWebhookSend resolves the channel settings and the exact bytes to POST.
func prepareWebhookSend(channel models.NotificationChannel, event NotificationEvent) (webhookSettings, []byte, error) {
	settings, err := readWebhookSettings(channel)
	if err != nil {
		return webhookSettings{}, nil, err
	}
	body, err := webhookBody(settings, event)
	if err != nil {
		return webhookSettings{}, nil, ErrWebhookMarshal
	}
	return settings, body, nil
}

// runWebhookSend performs the first attempt and schedules the background retry
// when the failure is transient and the process is not draining. The caller
// owns the delivery row's drain slot.
func runWebhookSend(channel models.NotificationChannel, settings webhookSettings, body []byte, deliveryID int64) error {
	attempt := postWebhookContext(currentSendContext(), settings, body)
	if attempt.ok() {
		updateDelivery(deliveryID, attempt, 1)
		return nil
	}
	if !attempt.permanent() && !draining() {
		// Hand the drain slot over synchronously so the drain can never observe
		// an empty registry between the first attempt and the retry goroutine.
		// A process without a delivery store (deliveryID == 0) still retries; it
		// simply has no row and no slot to track.
		if deliveryID != 0 {
			registerDelivery(deliveryID)
		}
		go retryWebhook(channel, settings, body, deliveryID)
	}
	updateDelivery(deliveryID, attempt, 1)
	// During a drain no retry runs. The row stays in "sending" until the drain
	// sweep closes it as failed with a reason (failInterruptedDeliveries), so a
	// single writer owns the terminal transition instead of racing the sweep.
	return attemptError(attempt)
}

// retryWebhook keeps trying a failed delivery on a growing backoff, updating the
// same delivery row so the log shows one line per event rather than one per try.
// The slot was already claimed by the caller; this goroutine only releases it.
// A shutdown during a backoff sleep or an in-flight attempt can therefore find
// and close the exact row, rather than losing it.
func retryWebhook(channel models.NotificationChannel, settings webhookSettings, body []byte, deliveryID int64) {
	if deliveryID != 0 {
		defer finishDelivery(deliveryID)
	}
	for i, delay := range webhookRetryDelays {
		if !sleepWithContext(currentSendContext(), delay) {
			// The drain deadline expired during the backoff: the sweep closes
			// the row once this goroutine has released its slot.
			return
		}
		attempt := postWebhookContext(currentSendContext(), settings, body)
		updateDelivery(deliveryID, attempt, i+2)
		if attempt.ok() {
			slog.Info("webhook delivery succeeded", "channel_id", channel.ID, "delivery_id", deliveryID, "attempt", i+2)
			return
		}
		if attempt.permanent() {
			return
		}
		// During a drain no further retry is scheduled. The drain sweep owns the
		// row from here on and closes it as failed, so this goroutine just stands
		// down and releases its slot.
		if draining() {
			return
		}
	}
	slog.Error("webhook delivery gave up", "channel_id", channel.ID, "delivery_id", deliveryID, "attempts", len(webhookRetryDelays)+1)
}

// sleepWithContext waits for the delay but returns early when the context
// expires, reporting false so callers know they were interrupted.
func sleepWithContext(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// closeInterruptedDelivery marks one row as a failed, replayable terminal state.
// Only rows still in "sending" are touched, so a late attempt update can never
// revive a row the drain sweep already closed.
func closeInterruptedDelivery(deliveryID int64, reason string) {
	if deliveryDB == nil || deliveryID == 0 {
		return
	}
	if _, err := deliveryDB.Exec(
		`UPDATE webhook_deliveries
		    SET status=$1, succeeded=FALSE, completed_at=NOW(), last_attempt_at=NOW(),
		        error=COALESCE(NULLIF(error, ''), $2)
		  WHERE id=$3 AND status=$4`,
		DeliveryStatusFailed, reason, deliveryID, DeliveryStatusSending); err != nil {
		slog.Error("failed to close interrupted webhook delivery", "delivery_id", deliveryID, "error", err)
	}
}

func attemptError(attempt webhookAttempt) error {
	if attempt.Err != nil {
		return attempt.Err
	}
	return &WebhookStatusError{StatusCode: attempt.StatusCode}
}

// DecodeChannelConfig reads the stored JSON config of a channel, always
// returning a usable map.
func DecodeChannelConfig(raw []byte) map[string]interface{} {
	config := map[string]interface{}{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &config)
	}
	return config
}

// SendHeartbeat delivers the periodic "the notification path is alive" event.
// It bypasses grouping: folding a heartbeat into an alert burst would defeat
// the point of sending it on a fixed cadence.
func SendHeartbeat(db *sql.DB, channel models.NotificationChannel) error {
	event := NotificationEvent{
		Event:      EventHeartbeat,
		EventID:    NewEventID(),
		DedupKey:   fmt.Sprintf("mm-heartbeat-%d", channel.ID),
		OccurredAt: time.Now().UTC(),
		Title:      "Middle Monitor heartbeat",
		Message:    "The notification path for this channel is alive.",
	}
	if db != nil {
		event.OrganizationID = channel.OrganizationID
		event.OrganizationSlug = orgSlug(db, channel.OrganizationID)
	}
	return deliverEvent(channel, event, nil)
}
