package services

import (
	"database/sql"
	"log/slog"
	"sync/atomic"
	"time"

	"middle-monitor/backend/models"
)

const (
	// abandonedAfter is how long a delivery must sit untouched before the
	// sweeper treats it as orphaned. It is longer than the whole in-process
	// backoff, so a live retry is never raced by the sweeper.
	abandonedAfter = 20 * time.Minute
	// maxRecoveryAttempts stops a receiver that is simply down from being
	// retried forever.
	maxRecoveryAttempts = 8
	recoveryBatchSize   = 50
	// drainFlushConcurrency bounds how many buffered groups are flushed at once
	// during a drain. High enough to keep a short drain on a slow receiver, low
	// enough not to fan a large in-memory buffer into an unbounded request burst.
	drainFlushConcurrency = 16
)

// pendingDelivery is one delivery nobody is retrying any more.
type pendingDelivery struct {
	id        int64
	channelID int64
	orgID     int64
	body      string
	attempts  int
}

// RecoverAbandonedDeliveries re-sends the deliveries left unfinished by a
// process that stopped mid-retry. Without it, a deploy during the backoff window
// silently drops the alert: the row stays open and nothing ever picks it up.
func RecoverAbandonedDeliveries(db *sql.DB) (int, error) {
	rows, err := db.Query(
		`SELECT id, channel_id, organization_id, request_body, attempts
		   FROM webhook_deliveries
		  WHERE completed_at IS NULL
		    AND status = $1
		    AND attempts < $2
		    AND last_attempt_at < NOW() - $3::interval
		  ORDER BY last_attempt_at
		  LIMIT $4`,
		DeliveryStatusSending, maxRecoveryAttempts, abandonedAfter.String(), recoveryBatchSize)
	if err != nil {
		return 0, err
	}

	pending := []pendingDelivery{}
	for rows.Next() {
		var d pendingDelivery
		if err := rows.Scan(&d.id, &d.channelID, &d.orgID, &d.body, &d.attempts); err != nil {
			rows.Close()
			return 0, err
		}
		pending = append(pending, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	recovered := 0
	for _, delivery := range pending {
		if resendPending(db, delivery) {
			recovered++
		}
	}
	return recovered, nil
}

func resendPending(db *sql.DB, delivery pendingDelivery) bool {
	channels, err := NewAlertService(db).GetChannelsByIDs([]int64{delivery.channelID}, delivery.orgID)
	if err != nil || len(channels) == 0 {
		// The channel is gone: close the row rather than sweeping it forever.
		giveUp(db, delivery.id, delivery.attempts)
		return false
	}

	settings, err := readWebhookSettings(channels[0])
	if err != nil {
		giveUp(db, delivery.id, delivery.attempts)
		return false
	}

	attempt := postWebhook(settings, []byte(delivery.body))
	updateDelivery(delivery.id, attempt, delivery.attempts+1)
	if attempt.ok() {
		slog.Info("webhook delivery recovered", "delivery_id", delivery.id, "attempt", delivery.attempts+1)
		return true
	}
	if delivery.attempts+1 >= maxRecoveryAttempts {
		giveUp(db, delivery.id, delivery.attempts+1)
	}
	return false
}

// giveUp closes a delivery the platform will not try again, so the log shows a
// final state instead of a row that looks perpetually in flight.
func giveUp(db *sql.DB, deliveryID int64, attempts int) {
	if _, err := db.Exec(
		`UPDATE webhook_deliveries
		    SET status=$1, succeeded=FALSE, completed_at = NOW(), attempts = $2,
		        last_attempt_at = NOW(),
		        error = COALESCE(NULLIF(error, ''), 'given up after the maximum number of attempts')
		  WHERE id = $3 AND status = $4`,
		DeliveryStatusFailed, attempts, deliveryID, DeliveryStatusSending); err != nil {
		slog.Error("failed to close webhook delivery", "delivery_id", deliveryID, "error", err)
	}
}

// DrainPendingDeliveries puts the notification pipeline into a recoverable
// terminal state before the process exits:
//
//  1. Admission closes: no new notification task and no new buffered group is
//     accepted after this point.
//  2. Every group still buffered in memory is flushed through the normal
//     delivery path, so alerts that had not reached group_wait are not dropped.
//  3. The call waits for every in-flight delivery to finish, bounded by
//     timeout. A hung channel has its request context canceled at the deadline.
//  4. Rows still unfinished when the deadline hits are closed as failed with a
//     recorded reason, i.e. replayable through the existing replay endpoint
//     after the restart.
//
// It returns when the drain is complete or the timeout elapses; it never waits
// on a slow channel past the deadline.
func DrainPendingDeliveries(timeout time.Duration) DrainReport {
	started := time.Now()
	ctx, cancel := beginDrain(timeout)
	defer cancel()
	defer endDrain()

	report := DrainReport{Timeout: timeout}

	// Take ownership of every buffered group before flushing, so a group timer
	// firing concurrently cannot send the same burst twice.
	groupMu.Lock()
	pending := make(map[string]*pendingGroup, len(groupBuffer))
	channels := make(map[string]models.NotificationChannel, len(groupBuffer))
	for key, group := range groupBuffer {
		pending[key] = group
		channels[key] = groupChannels[key]
	}
	groupBuffer = map[string]*pendingGroup{}
	groupChannels = map[string]models.NotificationChannel{}
	groupMu.Unlock()

	report.BufferedGroups = len(pending)
	// Flush concurrently but bounded: a long list of groups facing a slow
	// receiver must not add their latencies on top of each other, or the drain
	// could blow its deadline waiting in line. Each slot is reserved
	// synchronously before its goroutine starts, so waitForDeliveries can never
	// observe an empty registry while flushes are still warming up and return
	// before any of them ran. The sweep closes whatever the deadline interrupts.
	var flushErrCount atomic.Int32
	sem := make(chan struct{}, drainFlushConcurrency)
	for key, group := range pending {
		if len(group.events) == 0 {
			continue
		}
		slotKey := anonymousDeliveryKey()
		registerDelivery(slotKey)
		go func(key string, slotKey int64, group *pendingGroup) {
			defer finishDelivery(slotKey)
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := deliverDuringDrain(channels[key], mergeEvents(group.events), nil); err != nil {
				logGroupError(channels[key], len(group.events), err)
				flushErrCount.Add(1)
			}
		}(key, slotKey, group)
	}

	// This is the deadline gate: it returns no later than ctx's deadline even if
	// a sender cannot be interrupted (for example an SMTP client without a
	// context). The process still exits on time; webhook rows that did not finish
	// are closed as failed by the sweep below.
	waitForDeliveries(ctx)
	report.FlushErrors = int(flushErrCount.Load())

	// Close every row still open at the end of the drain. That covers both the
	// sends interrupted by the deadline (still registered) and the ones that
	// failed fast and already released their slot: neither may stay "sending".
	interrupted, err := openDeliveryIDs(deliveryDB)
	if err != nil {
		slog.Error("failed to list open webhook deliveries for the drain sweep", "error", err)
	}
	failInterruptedDeliveries(deliveryDB, interrupted)
	report.Interrupted = len(interrupted)
	report.Elapsed = time.Since(started)
	if report.Elapsed >= timeout {
		report.TimedOut = true
	}

	slog.Info("notification drain complete",
		"buffered_groups", report.BufferedGroups,
		"interrupted_deliveries", report.Interrupted,
		"flush_errors", report.FlushErrors,
		"elapsed", report.Elapsed,
		"timed_out", report.TimedOut)
	return report
}

// DrainReport summarizes one drain for the shutdown logs.
type DrainReport struct {
	// Timeout is the bound the drain was invoked with.
	Timeout time.Duration
	// Elapsed is how long the drain actually took.
	Elapsed time.Duration
	// BufferedGroups is how many in-memory groups were flushed.
	BufferedGroups int
	// Interrupted is how many delivery rows had to be closed as failed because
	// they did not finish before the deadline.
	Interrupted int
	// FlushErrors counts buffered groups whose flush returned an error.
	FlushErrors int
	// TimedOut reports whether the deadline elapsed with work still in flight.
	TimedOut bool
}

// FlushPendingGroups keeps the historical entry point used by the shutdown
// hooks: it drains with the default bounded timeout rather than firing buffered
// groups without any protection for their asynchronous deliveries.
func FlushPendingGroups() {
	DrainPendingDeliveries(DefaultDrainTimeout)
}
