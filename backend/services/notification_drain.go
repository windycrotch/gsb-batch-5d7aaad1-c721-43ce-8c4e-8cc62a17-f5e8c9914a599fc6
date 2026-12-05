package services

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"
)

// Delivery statuses recorded on webhook_deliveries.status. They are the three
// states the delivery list and the replay endpoint reason about.
const (
	// DeliveryStatusSending means the row is open: an attempt is running or a
	// retry is scheduled. Only the drain sweep may close it as a failure.
	DeliveryStatusSending = "sending"
	// DeliveryStatusSucceeded is the success terminal state. It is never
	// replayed: re-sending an acknowledged alert would page people twice.
	DeliveryStatusSucceeded = "succeeded"
	// DeliveryStatusFailed is the replayable terminal state: the row carries
	// the last error and waits for an explicit replay or the recovery sweeper.
	DeliveryStatusFailed = "failed"
)

// DefaultDrainTimeout bounds the whole notification drain: waiting for in-flight
// deliveries and flushing buffered groups. A channel that never answers must not
// keep the process alive past this point; its rows become failed and replayable.
const DefaultDrainTimeout = 25 * time.Second

// drainInFlight tracks every delivery the process still owes an outcome for.
//
// The registry has two kinds of entries because the delivery log only covers
// webhook-family channels:
//   - positive keys are webhook_deliveries row ids, so the drain sweep can
//     close the exact rows that were interrupted;
//   - non-positive keys stand in for sends on channels without a row (email,
//     Telegram, ...) which are simply waited on.
//
// beginDrain flips the process into draining mode, after which admission is
// refused: no new notification can enqueue, though work already admitted runs to
// completion (or until the deadline, when its context is canceled).
var drainInFlight = struct {
	mu       sync.Mutex
	draining bool
	active   map[int64]int
	waiters  map[chan struct{}]struct{}
	nextAnon int64
}{
	active:  map[int64]int{},
	waiters: map[chan struct{}]struct{}{},
}

// draining reports whether the process has stopped accepting delivery work.
func draining() bool {
	drainInFlight.mu.Lock()
	defer drainInFlight.mu.Unlock()
	return drainInFlight.draining
}

// beginDrain switches admission off and returns a context canceled at the
// deadline. Work admitted before the call keeps running; when the deadline
// expires the process-wide send root (see currentSendContext) is canceled,
// interrupting even those requests that were built before the drain began.
func beginDrain(timeout time.Duration) (context.Context, context.CancelFunc) {
	drainInFlight.mu.Lock()
	drainInFlight.draining = true
	drainInFlight.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	// Cancel the send root only when the deadline actually expires. An early
	// cancel (the drain finished inside its timeout) must not cancel in-flight
	// sends, since nothing was interrupted.
	context.AfterFunc(ctx, func() {
		if ctx.Err() == context.DeadlineExceeded {
			cancelSendRoot()
		}
	})
	return ctx, cancel
}

// endDrain re-arms the send root after a drain. Production drains once at
// process exit and never needs this, but re-arming keeps the global root usable
// for the next test: later sends then fail cleanly at the admission boundary
// (ErrDraining only applies while a drain is active) rather than inheriting a
// stale context cancellation.
func endDrain() {
	rearmSendRoot()
}

// sendRoot is the parent of every outbound send. It is an ordinary cancellable
// context: open while the process serves traffic and canceled when a drain's
// deadline expires, so requests already in flight when the drain began are
// interruptible (a context created after the fact could not reach them). Each
// request layers its own per-attempt timeout on top via context.WithTimeout, so
// it is interrupted by whichever comes first. endDrain (production) and
// resetDeliveryDrain (tests) re-arm it for the next drain.
var (
	drainMu                 sync.RWMutex
	sendRootCtx, rootCancel = context.WithCancel(context.Background())
)

func currentSendContext() context.Context {
	drainMu.RLock()
	defer drainMu.RUnlock()
	return sendRootCtx
}

// cancelSendRoot fires the broadcast cancellation at the drain deadline.
func cancelSendRoot() {
	drainMu.RLock()
	cancel := rootCancel
	drainMu.RUnlock()
	cancel()
}

// rearmSendRoot creates a fresh open root after the previous one was canceled.
func rearmSendRoot() {
	drainMu.Lock()
	defer drainMu.Unlock()
	if sendRootCtx.Err() != nil {
		sendRootCtx, rootCancel = context.WithCancel(context.Background())
	}
}

// admitDelivery refuses new work once draining started. On success the caller
// owns a registration under key and must call finishDelivery exactly once.
func admitDelivery(key int64) bool {
	drainInFlight.mu.Lock()
	defer drainInFlight.mu.Unlock()
	if drainInFlight.draining {
		return false
	}
	drainInFlight.active[key]++
	return true
}

// registerDelivery tracks work that was already admitted (a retry goroutine, a
// group flush) and therefore must not be refused at the drain boundary.
func registerDelivery(key int64) {
	drainInFlight.mu.Lock()
	defer drainInFlight.mu.Unlock()
	drainInFlight.active[key]++
}

// finishDelivery releases one registration, waking the drain once nothing is in
// flight any more.
func finishDelivery(key int64) {
	drainInFlight.mu.Lock()
	remaining := drainInFlight.active[key] - 1
	if remaining <= 0 {
		delete(drainInFlight.active, key)
	} else {
		drainInFlight.active[key] = remaining
	}
	idle := len(drainInFlight.active) == 0
	var waiters []chan struct{}
	if idle {
		for ch := range drainInFlight.waiters {
			waiters = append(waiters, ch)
		}
		drainInFlight.waiters = map[chan struct{}]struct{}{}
	}
	drainInFlight.mu.Unlock()

	for _, ch := range waiters {
		close(ch)
	}
}

// anonymousDeliveryKey mints the key of a send that has no delivery row.
func anonymousDeliveryKey() int64 {
	drainInFlight.mu.Lock()
	defer drainInFlight.mu.Unlock()
	drainInFlight.nextAnon--
	return drainInFlight.nextAnon
}

// trackAnonymousDelivery reserves an anonymous slot for a channel without a
// delivery row. It returns ErrDraining's condition as ok=false once shutdown
// stopped accepting work.
func trackAnonymousDelivery() (int64, bool) {
	drainInFlight.mu.Lock()
	defer drainInFlight.mu.Unlock()
	if drainInFlight.draining {
		return 0, false
	}
	drainInFlight.nextAnon--
	key := drainInFlight.nextAnon
	drainInFlight.active[key]++
	return key, true
}

// waitForDeliveries blocks until every tracked delivery finishes or the context
// expires. It never errors on timeout: the caller sweeps the rows that did not
// make it.
func waitForDeliveries(ctx context.Context) {
	drainInFlight.mu.Lock()
	if len(drainInFlight.active) == 0 {
		drainInFlight.mu.Unlock()
		return
	}
	ch := make(chan struct{})
	drainInFlight.waiters[ch] = struct{}{}
	drainInFlight.mu.Unlock()

	select {
	case <-ch:
	case <-ctx.Done():
		drainInFlight.mu.Lock()
		delete(drainInFlight.waiters, ch)
		drainInFlight.mu.Unlock()
	}
}

// openDeliveryIDs returns every webhook delivery row still in the "sending"
// state. This is wider than the in-memory registry: a send that failed quickly
// already released its drain slot by the time the sweep runs, but its row is
// still open because no retry runs during a drain. Those rows must land as
// failed and replayable too, rather than silently staying "sending".
func openDeliveryIDs(db *sql.DB) ([]int64, error) {
	if db == nil {
		return nil, nil
	}
	rows, err := db.Query(
		`SELECT id FROM webhook_deliveries
		  WHERE status = $1 AND completed_at IS NULL`,
		DeliveryStatusSending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// failInterruptedDeliveries closes the rows still in flight when the drain
// deadline hits, so the delivery log shows a failed terminal state with a
// replayable reason instead of a "sending" row nothing will ever finish.
func failInterruptedDeliveries(db *sql.DB, ids []int64) {
	if db == nil || len(ids) == 0 {
		return
	}
	for _, id := range ids {
		if _, err := db.Exec(
			`UPDATE webhook_deliveries
			    SET status=$1, succeeded=FALSE, completed_at=NOW(), last_attempt_at=NOW(),
			        error=COALESCE(NULLIF(error, ''), $2)
			  WHERE id=$3 AND status=$4`,
			DeliveryStatusFailed, "interrupted by shutdown before the delivery completed",
			id, DeliveryStatusSending); err != nil {
			slog.Error("failed to close interrupted webhook delivery", "delivery_id", id, "error", err)
		}
	}
}

// resetDeliveryDrain clears the process-global drain state. It exists for tests
// that exercise the drain; production code only ever drains once, at exit.
func resetDeliveryDrain() {
	drainInFlight.mu.Lock()
	drainInFlight.draining = false
	drainInFlight.active = map[int64]int{}
	drainInFlight.waiters = map[chan struct{}]struct{}{}
	drainInFlight.nextAnon = 0
	drainInFlight.mu.Unlock()

	endDrain()
}
