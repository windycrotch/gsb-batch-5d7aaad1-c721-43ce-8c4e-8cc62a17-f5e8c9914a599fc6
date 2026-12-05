package agent

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/aero-arc/aero-arc-protos/gen/go/aeroarc/agent/v1"
	"github.com/makinje/aero-arc-agent/internal/wal"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// waitForPermitDepth blocks until the stream window holds want permits or the
// deadline passes. Every in-flight frame owns one permit, so the depth is the
// observable quota accounting of the sender.
func waitForPermitDepth(t *testing.T, window *telemetryStreamWindow, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(window.permits) == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("window permit depth = %d, want %d", len(window.permits), want)
}

func newDeliveryTestWAL(t *testing.T, batchSize int64) *wal.WAL {
	t.Helper()
	w, err := wal.New(context.Background(), filepath.Join(t.TempDir(), "delivery.db"), batchSize, time.Millisecond)
	if err != nil {
		t.Fatalf("open WAL: %v", err)
	}
	t.Cleanup(func() {
		if err := w.Close(); err != nil {
			t.Errorf("close WAL: %v", err)
		}
	})
	return w
}

func appendDeliveryFrames(t *testing.T, w *wal.WAL, count int) []uint64 {
	t.Helper()
	ids := make([]uint64, count)
	for index := range ids {
		id, err := w.Append(context.Background(), &agentv1.TelemetryFrame{
			AgentId:      "agent-1",
			SentAtUnixNs: int64(index + 1),
			MsgName:      "heartbeat",
		})
		if err != nil {
			t.Fatalf("append frame %d: %v", index, err)
		}
		ids[index] = uint64(id)
	}
	return ids
}

// TestTelemetryACKWorkerReleasesPermitsOnlyAfterDurableBatchCommit drives the
// production bounded ACK worker (the same goroutine runAckLoop starts) and
// proves that permits return to the window only after the delivered batch
// commits in SQLite, while a duplicate ACK after the terminal commit never
// over-releases quota.
func TestTelemetryACKWorkerReleasesPermitsOnlyAfterDurableBatchCommit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const windowSize = 4
	w := newDeliveryTestWAL(t, windowSize)
	ids := appendDeliveryFrames(t, w, windowSize)

	a := &Agent{wal: w, options: &AgentOptions{WALBatchSize: windowSize}}
	a.telemetryMaxInflight.Store(windowSize)

	ownerCtx := withTelemetryStreamOwner(ctx, "ack-worker-stream")
	ownerCtx = withTelemetryStreamWindow(ownerCtx, windowSize)
	window := telemetryWindow(ownerCtx)

	if rows, err := w.MarkPendingBatchOwned(ctx, ids, "ack-worker-stream"); err != nil || rows != windowSize {
		t.Fatalf("reserve owned batch = %d, %v", rows, err)
	}
	for range ids {
		if err := acquireTelemetryPermit(ownerCtx); err != nil {
			t.Fatalf("acquire permit: %v", err)
		}
	}
	if depth := len(window.permits); depth != windowSize {
		t.Fatalf("permits after reservation = %d, want full window %d", depth, windowSize)
	}

	ackQueue := make(chan *agentv1.TelemetryAck, windowSize*2)
	workerDone := make(chan error, 1)
	go func() { workerDone <- a.runTelemetryACKWorker(ownerCtx, ackQueue) }()

	for _, id := range ids {
		ackQueue <- &agentv1.TelemetryAck{Seq: id, Status: agentv1.TelemetryAck_STATUS_OK}
	}
	// A duplicate delivered ACK for an already-terminal row is idempotent and
	// must not release a second permit.
	ackQueue <- &agentv1.TelemetryAck{Seq: ids[0], Status: agentv1.TelemetryAck_STATUS_OK}
	waitForPermitDepth(t, window, 0)

	if outstanding, err := w.CountOutstanding(ctx); err != nil || outstanding != 0 {
		t.Fatalf("outstanding after durable ACK batch = %d, %v; want zero", outstanding, err)
	}
	if entries, err := w.ReadUndelivered(ctx, 10); err != nil || len(entries) != 0 {
		t.Fatalf("delivered rows still readable as undelivered: %#v %v", entries, err)
	}

	cancel()
	select {
	case err := <-workerDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ACK worker error = %v, want cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ACK worker did not stop on context cancellation")
	}
}

// TestNonOKTerminalACKsReleaseWindowQuotaAndDurablySettleRows covers both
// non-delivered terminal dispositions: a permanent rejection isolates the row
// in quarantine and a retryable status returns it to the written queue. Each
// is a terminal durable outcome that must release the frame's window permit,
// and contradictory follow-up ACKs must not move the settled row again.
func TestNonOKTerminalACKsReleaseWindowQuotaAndDurablySettleRows(t *testing.T) {
	ctx := withTelemetryStreamOwner(context.Background(), "non-ok-stream")
	ctx = withTelemetryStreamWindow(ctx, 3)
	window := telemetryWindow(ctx)
	w := newDeliveryTestWAL(t, 3)
	ids := appendDeliveryFrames(t, w, 3)
	a := &Agent{wal: w, options: &AgentOptions{WALBatchSize: 3}}

	reserveAndAcquire := func(seqs []uint64) {
		t.Helper()
		if rows, err := w.MarkPendingBatchOwned(ctx, seqs, "non-ok-stream"); err != nil || rows != int64(len(seqs)) {
			t.Fatalf("reserve %v = %d, %v", seqs, rows, err)
		}
		for range seqs {
			if err := acquireTelemetryPermit(ctx); err != nil {
				t.Fatalf("acquire permit: %v", err)
			}
		}
	}

	// Permanent rejection: quarantined is terminal and releases quota.
	reserveAndAcquire(ids[:1])
	err := a.handleTelemetryAck(ctx, &agentv1.TelemetryAck{
		Seq: ids[0], Status: agentv1.TelemetryAck_STATUS_PERMANENT_ERROR, Error: "relay rejected payload",
	})
	if !errors.Is(err, ErrTelemetryRejected) {
		t.Fatalf("permanent ACK error = %v, want %v", err, ErrTelemetryRejected)
	}
	if depth := len(window.permits); depth != 0 {
		t.Fatalf("permanent rejection leaked %d permits", depth)
	}
	// A late OK ACK must not resurrect a quarantined row; check before any
	// quarantine retention cleanup deletes the evidence row.
	if err := a.handleTelemetryAck(ctx, &agentv1.TelemetryAck{Seq: ids[0], Status: agentv1.TelemetryAck_STATUS_OK}); !errors.Is(err, wal.ErrTelemetryAckConflict) {
		t.Fatalf("contradictory ACK after quarantine = %v, want conflict", err)
	}
	if depth := len(window.permits); depth != 0 {
		t.Fatalf("contradictory ACK altered permit accounting: depth=%d", depth)
	}
	if deleted, err := w.CleanupQuarantined(ctx, 0); err != nil || deleted != 1 {
		t.Fatalf("quarantine evidence = %d, %v; want one preserved row", deleted, err)
	}

	// Retryable status: back in the written retry queue with quota released.
	// The first phase legitimately returned one permit, so drain the buffered
	// progress signal to observe this independent phase's accounting.
	select {
	case <-window.progress:
	default:
	}
	if depth := len(window.permits); depth != 0 {
		t.Fatalf("window not empty before retry phase: depth=%d", depth)
	}
	reserveAndAcquire(ids[1:2])
	err = a.handleTelemetryAck(ctx, &agentv1.TelemetryAck{
		Seq: ids[1], Status: agentv1.TelemetryAck_STATUS_RETRY_WITH_BACKOFF, Error: "transient relay overload",
	})
	if !errors.Is(err, ErrTelemetryRetry) {
		t.Fatalf("retry ACK error = %v, want %v", err, ErrTelemetryRetry)
	}
	if depth := len(window.permits); depth != 0 {
		t.Fatalf("retry disposition leaked %d permits", depth)
	}
	// ids[2] was also reserved by the earlier wide batch; assert the retried
	// row itself returned to written without assuming the sibling's state.
	entries, err := w.ReadUndelivered(ctx, 10)
	if err != nil {
		t.Fatalf("read undelivered after retry: %v", err)
	}
	found := false
	for _, entry := range entries {
		if uint64(entry.ID) == ids[1] {
			found = true
		}
	}
	if !found {
		t.Fatalf("retry queue = %#v; want sequence %d back in written state", entries, ids[1])
	}
	// A late permanent rejection against a now-written row is a conflict, not a
	// quarantine, and never consumes a permit.
	if err := a.handleTelemetryAck(ctx, &agentv1.TelemetryAck{Seq: ids[1], Status: agentv1.TelemetryAck_STATUS_PERMANENT_ERROR}); !errors.Is(err, wal.ErrTelemetryAckConflict) {
		t.Fatalf("contradictory ACK after retry requeue = %v, want conflict", err)
	}
	if depth := len(window.permits); depth != 0 {
		t.Fatalf("conflicting ACK altered permit accounting: depth=%d", depth)
	}
}

// TestPartialSendFailureWithMixedTerminalACKsBalancesQuotaAndRequeuesPeers
// proves the mid-batch failure contract when the already-sent peers reached
// different terminal outcomes: one delivered, one quarantined, one merely
// sent. The unsent peer never leaves written. Cleanup must requeue only the
// still-pending sent peer, keep every terminal row settled, and leak no quota.
func TestPartialSendFailureWithMixedTerminalACKsBalancesQuotaAndRequeuesPeers(t *testing.T) {
	ctx := withTelemetryStreamOwner(context.Background(), "mixed-terminal-stream")
	ctx = withTelemetryStreamWindow(ctx, 4)
	window := telemetryWindow(ctx)
	w := newDeliveryTestWAL(t, 4)
	ids := appendDeliveryFrames(t, w, 4)
	a := &Agent{wal: w, options: &AgentOptions{WALBatchSize: 4}}

	sendErr := errors.New("stream reset mid batch")
	sends := 0
	// The transport accepts the first three frames of the reserved batch and
	// fails permanently thereafter. A permanent failure (rather than one keyed
	// to the call index) prevents the sender from successfully replaying the
	// requeued peers inside the same handleTelemetryFrames invocation.
	stream := &mockStream{sendFunc: func(message *agentv1.AgentStreamMessage) error {
		frame := message.GetTelemetryFrame()
		if frame == nil {
			t.Fatalf("unexpected non-telemetry send: %+v", message)
		}
		if sends >= 3 {
			return sendErr // fourth frame is never transmitted
		}
		sends++
		switch frame.GetSeq() {
		case ids[0]:
			if err := a.handleTelemetryAck(ctx, &agentv1.TelemetryAck{Seq: ids[0], Status: agentv1.TelemetryAck_STATUS_OK}); err != nil {
				t.Fatalf("delivered peer ACK: %v", err)
			}
		case ids[1]:
			if err := a.handleTelemetryAck(ctx, &agentv1.TelemetryAck{Seq: ids[1], Status: agentv1.TelemetryAck_STATUS_PERMANENT_ERROR, Error: "isolated peer"}); err == nil {
				t.Fatal("permanent rejection must surface its terminal error")
			}
		case ids[2]:
			// Sent but never acknowledged.
		default:
			t.Fatalf("unexpected frame transmitted before the failed fourth send: %d", frame.GetSeq())
		}
		return nil
	}}

	if err := a.handleTelemetryFrames(ctx, stream); !errors.Is(err, sendErr) {
		t.Fatalf("handleTelemetryFrames() error = %v, want send failure", err)
	}
	if sends != 3 {
		t.Fatalf("transmitted frames = %d, want three before the failed fourth send", sends)
	}
	if depth := len(window.permits); depth != 0 {
		t.Fatalf("partial batch failure leaked %d permits", depth)
	}

	// Only the unacknowledged sent peer and the never-sent peer return to the
	// retry queue, in FIFO order.
	entries, err := w.ReadUndelivered(ctx, 10)
	if err != nil || len(entries) != 2 || uint64(entries[0].ID) != ids[2] || uint64(entries[1].ID) != ids[3] {
		t.Fatalf("retry queue after mixed-terminal failure = %#v, %v; want %d,%d", entries, err, ids[2], ids[3])
	}
	// Delivered and quarantined terminal rows cannot regress.
	if rows, err := w.MarkWrittenBatch(ctx, ids[:2]); err != nil || rows != 0 {
		t.Fatalf("terminal rows regressed during cleanup check = %d, %v", rows, err)
	}
	if deleted, err := w.CleanupQuarantined(ctx, 0); err != nil || deleted != 1 {
		t.Fatalf("quarantine evidence = %d, %v; want the single isolated peer", deleted, err)
	}
	if outstanding, err := w.CountOutstanding(ctx); err != nil || outstanding != 2 {
		t.Fatalf("outstanding after failure = %d, %v; want two requeueable peers", outstanding, err)
	}
}

// TestReconnectRequeuesOldStreamPendingRowsWhileTerminalRowsSurvive runs the
// full reconnect supervisor. The first stream acknowledges one row delivered
// and isolates a second before the stream dies; teardown must return only the
// old stream's still-pending rows to written, and the second stream must
// redeliver exactly those peers without ever re-sending terminal rows.
func TestReconnectRequeuesOldStreamPendingRowsWhileTerminalRowsSurvive(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	w, err := wal.New(context.Background(), filepath.Join(t.TempDir(), "reconnect.db"), 10, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := w.Close(); err != nil {
			t.Errorf("close WAL: %v", err)
		}
	})
	ids := appendDeliveryFrames(t, w, 4)

	a := &Agent{
		options:        &AgentOptions{RelayTarget: "test:1234", WALBatchSize: 10},
		backoffInitial: time.Millisecond,
		backoffMax:     time.Millisecond,
		wal:            w,
	}
	a.telemetryMaxInflight.Store(10)

	a.dialFn = func(context.Context) (*grpc.ClientConn, error) {
		return grpc.NewClient("passthrough:///bufnet", grpc.WithTransportCredentials(insecure.NewCredentials()))
	}
	a.registerFn = func(context.Context) error { return nil }
	a.sleepWithBack = func(context.Context, time.Duration) bool { return true }

	var dialCount atomic.Int32
	allFirstFramesSent := make(chan struct{})
	var firstSends atomic.Int32
	var secondMu sync.Mutex
	var secondStreamSends []uint64

	a.openStreamFn = func(openCtx context.Context) (grpc.BidiStreamingClient[agentv1.AgentStreamMessage, agentv1.RelayStreamMessage], error) {
		attempt := dialCount.Add(1)
		if attempt == 1 {
			// First stream accepts every frame; the ACK loop settles two peers
			// once the whole batch is in flight.
			return &mockStream{sendFunc: func(*agentv1.AgentStreamMessage) error {
				if firstSends.Add(1) >= int32(len(ids)) {
					close(allFirstFramesSent)
				}
				return nil
			}}, nil
		}
		// Second stream redelivers the surviving, requeued peers and receives
		// fresh ACKs under the new stream owner.
		return &mockStream{sendFunc: func(message *agentv1.AgentStreamMessage) error {
			frame := message.GetTelemetryFrame()
			if frame == nil {
				return nil
			}
			secondMu.Lock()
			secondStreamSends = append(secondStreamSends, frame.GetSeq())
			secondMu.Unlock()
			return a.handleTelemetryAck(openCtx, &agentv1.TelemetryAck{Seq: frame.GetSeq(), Status: agentv1.TelemetryAck_STATUS_OK})
		}}, nil
	}
	a.ackLoopFn = func(ackCtx context.Context, _ grpc.BidiStreamingClient[agentv1.AgentStreamMessage, agentv1.RelayStreamMessage]) error {
		if dialCount.Load() == 1 {
			select {
			case <-allFirstFramesSent:
			case <-ackCtx.Done():
				return ackCtx.Err()
			}
			if err := a.handleTelemetryAck(ackCtx, &agentv1.TelemetryAck{Seq: ids[0], Status: agentv1.TelemetryAck_STATUS_OK}); err != nil {
				return err
			}
			if err := a.handleTelemetryAck(ackCtx, &agentv1.TelemetryAck{Seq: ids[1], Status: agentv1.TelemetryAck_STATUS_PERMANENT_ERROR, Error: "isolated before reconnect"}); err == nil {
				return errors.New("permanent rejection must return its terminal error")
			}
			return errors.New("first stream broke after terminal ACKs")
		}
		// Second stream: stop the supervisor once the redelivered peers settle.
		for {
			outstanding, err := w.CountOutstanding(ackCtx)
			if err != nil {
				return err
			}
			if outstanding == 0 {
				cancel()
				return ackCtx.Err()
			}
			select {
			case <-ackCtx.Done():
				return ackCtx.Err()
			case <-time.After(5 * time.Millisecond):
			}
		}
	}

	runErr := make(chan error, 1)
	go func() { runErr <- a.runWithReconnect(ctx) }()
	select {
	case err := <-runErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("runWithReconnect() error = %v, want cancellation", err)
		}
	case <-time.After(4 * time.Second):
		cancel()
		t.Fatal("reconnect supervisor did not converge the surviving backlog")
	}

	wantSends := map[uint64]bool{ids[2]: true, ids[3]: true}
	if len(secondStreamSends) != len(wantSends) {
		t.Fatalf("second stream sends = %v, want exactly %v", secondStreamSends, []uint64{ids[2], ids[3]})
	}
	for _, sent := range secondStreamSends {
		if !wantSends[sent] {
			t.Fatalf("second stream re-sent terminal or unknown row %d; sends=%v", sent, secondStreamSends)
		}
	}
	if outstanding, err := w.CountOutstanding(context.Background()); err != nil || outstanding != 0 {
		t.Fatalf("final outstanding = %d, %v; want zero", outstanding, err)
	}
	if deleted, err := w.CleanupQuarantined(context.Background(), 0); err != nil || deleted != 1 {
		t.Fatalf("quarantine survived reconnect = %d, %v; want one row", deleted, err)
	}
}

// TestFullWindowDurableACKProgressRenewsTimeoutEpoch proves the full-window
// deadline is renewed by every durable ACK rather than being one global
// budget. It drives the production permit window deterministically: with the
// sole permit held, three successive blocked acquisitions are each released
// by an explicit durable-ACK progress signal, and a final acquisition with no
// progress still observes the epoch timeout. Because every wake-up is
// signaled rather than timed, the result is independent of machine load; the
// only wall-clock wait observes the production timer itself with a generous
// margin. A single non-renewing deadline would let an earlier epoch's timer
// expire a later acquisition instead of allowing all three renewals.
func TestFullWindowDurableACKProgressRenewsTimeoutEpoch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const epoch = 200 * time.Millisecond
	ctx = withTelemetryStreamWindow(ctx, 1)
	window := telemetryWindow(ctx)
	window.progressTimeout = epoch

	// Occupy the sole permit. Filling to capacity also drains any progress
	// signal buffered before this full-window epoch began.
	if err := acquireTelemetryPermit(ctx); err != nil {
		t.Fatalf("fill window: %v", err)
	}
	if depth := len(window.permits); depth != 1 {
		t.Fatalf("permit depth after fill = %d, want 1", depth)
	}

	// Three independent full-window epochs, each unblocked only by durable ACK
	// progress. The permit the woken acquisition takes is returned again so the
	// next epoch starts with the window refilled.
	for cycle := 0; cycle < 3; cycle++ {
		acquired := make(chan error, 1)
		go func() { acquired <- acquireTelemetryPermit(ctx) }()

		// The full permits channel makes this acquisition block; confirm it has
		// not completed before any durable ACK progress is signaled.
		select {
		case err := <-acquired:
			t.Fatalf("cycle %d acquired a permit before durable ACK progress: %v", cycle, err)
		case <-time.After(25 * time.Millisecond):
		}

		// One committed durable ACK releases a permit, signals progress, and
		// renews the deadline; the blocked acquisition then succeeds.
		releaseTelemetryPermit(ctx)
		select {
		case err := <-acquired:
			if err != nil {
				t.Fatalf("cycle %d acquisition after durable progress: %v", cycle, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("cycle %d acquisition was not released by durable ACK progress", cycle)
		}
	}
	if depth := len(window.permits); depth != 1 {
		t.Fatalf("permit depth after renewal cycles = %d, want the window refilled to 1", depth)
	}

	// Without further progress, a blocked acquisition must still observe the
	// epoch timeout so a silent relay cannot hang the sender forever.
	blocked := make(chan error, 1)
	go func() { blocked <- acquireTelemetryPermit(ctx) }()
	select {
	case err := <-blocked:
		if !errors.Is(err, errTelemetryACKProgressTimeout) {
			t.Fatalf("silent full-window error = %v, want %v", err, errTelemetryACKProgressTimeout)
		}
	case <-time.After(time.Second):
		t.Fatal("full window without progress did not enforce its timeout")
	}
}

// TestControlPlaneClearContextAnsweredDuringACKBurst proves the bounded ACK
// queue keeps the single control-dispatch loop responsive: while telemetry
// ACKs are still queued for the durable worker, an operation-context clear
// command is handled and answered promptly instead of waiting on per-frame
// SQLite commits.
func TestControlPlaneClearContextAnsweredDuringACKBurst(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const windowSize = 50
	w := newDeliveryTestWAL(t, windowSize)
	ids := appendDeliveryFrames(t, w, windowSize)
	a := &Agent{wal: w, options: &AgentOptions{WALBatchSize: windowSize}}
	a.telemetryMaxInflight.Store(windowSize)

	ownerCtx := withTelemetryStreamOwner(ctx, "control-burst-stream")
	ownerCtx = withTelemetryStreamWindow(ownerCtx, windowSize)

	incoming := make(chan *agentv1.RelayStreamMessage, windowSize+2)
	stream := &mockStream{
		recvFunc: func() (*agentv1.RelayStreamMessage, error) {
			select {
			case message := <-incoming:
				return message, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	controlACK := make(chan *agentv1.OperationContextCommandAck, 1)
	stream.sendFunc = func(message *agentv1.AgentStreamMessage) error {
		if ack := message.GetOperationContextCommandAck(); ack != nil {
			select {
			case controlACK <- ack:
			default:
			}
		}
		return nil
	}

	// Establish an active operation context so the clear has real durable
	// state to remove.
	if err := a.handleSetOperationContext(ctx, &mockStream{}, &agentv1.SetOperationContextCommand{
		CommandId: "set-before-burst",
		Context:   &agentv1.OperationContext{AircraftId: "aircraft-1", FlightId: "flight-1", IntentId: "intent-1", IntentVersion: 1},
	}); err != nil {
		t.Fatal(err)
	}

	// Queue a full-window ACK burst ahead of the control command. The rows are
	// reserved for this stream owner and every permit is held, matching the
	// in-flight state the durable ACK worker is allowed to settle.
	if rows, err := w.MarkPendingBatchOwned(ctx, ids, "control-burst-stream"); err != nil || rows != windowSize {
		t.Fatalf("reserve burst batch = %d, %v", rows, err)
	}
	for range ids {
		if err := acquireTelemetryPermit(ownerCtx); err != nil {
			t.Fatalf("acquire burst permit: %v", err)
		}
	}
	for _, id := range ids {
		incoming <- &agentv1.RelayStreamMessage{Payload: &agentv1.RelayStreamMessage_TelemetryAck{
			TelemetryAck: &agentv1.TelemetryAck{Seq: id, Status: agentv1.TelemetryAck_STATUS_OK},
		}}
	}
	incoming <- &agentv1.RelayStreamMessage{Payload: &agentv1.RelayStreamMessage_ClearOperationContext{
		ClearOperationContext: &agentv1.ClearOperationContextCommand{
			CommandId: "clear-during-burst", FlightId: "flight-1",
		},
	}}

	ackDone := make(chan error, 1)
	go func() { ackDone <- a.runAckLoop(ownerCtx, stream) }()

	select {
	case ack := <-controlACK:
		if ack.GetCommandId() != "clear-during-burst" {
			t.Fatalf("control ack command ID = %q", ack.GetCommandId())
		}
		if ack.GetStatus() != agentv1.OperationContextCommandAck_STATUS_APPLIED {
			t.Fatalf("clear during ACK burst status = %v, error %q", ack.GetStatus(), ack.GetError())
		}
		if ack.GetActiveContext() != nil {
			t.Fatalf("active context survived the clear: %+v", ack.GetActiveContext())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("operation-context clear was not answered while the ACK burst drained")
	}

	// The queued telemetry ACKs still durably settle without losing frames.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		outstanding, err := w.CountOutstanding(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if outstanding == 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if outstanding, err := w.CountOutstanding(context.Background()); err != nil || outstanding != 0 {
		t.Fatalf("outstanding after burst = %d, %v; want zero", outstanding, err)
	}
	if active, ok, err := w.LoadOperationContext(context.Background()); err != nil || ok {
		t.Fatalf("operation context after clear = %+v ok=%v err=%v; want cleared", active, ok, err)
	}
	cancel()
	select {
	case err := <-ackDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ACK loop error = %v, want cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ACK loop did not stop on cancellation")
	}
}

// TestLateACKFromOldStreamCannotMutateRowsReownedOrSettledByNewStream proves
// the durable stream-owner fence end-to-end through handleTelemetryAck. After
// teardown requeues an old stream's pending rows, a new stream that
// re-reserves one of them is protected from the old stream's late ACKs; a row
// that returned to written rejects a late delivery; and an already-terminal
// row answers an old-stream duplicate ACK idempotently. None of the rejected
// or duplicate ACKs may move window quota.
func TestLateACKFromOldStreamCannotMutateRowsReownedOrSettledByNewStream(t *testing.T) {
	w := newDeliveryTestWAL(t, 3)
	ids := appendDeliveryFrames(t, w, 3)

	oldCtx := withTelemetryStreamOwner(context.Background(), "old-stream")
	oldCtx = withTelemetryStreamWindow(oldCtx, 3)
	oldWindow := telemetryWindow(oldCtx)
	newCtx := withTelemetryStreamOwner(context.Background(), "new-stream")
	newCtx = withTelemetryStreamWindow(newCtx, 2)
	newWindow := telemetryWindow(newCtx)

	a := &Agent{wal: w, options: &AgentOptions{WALBatchSize: 3}}

	// The old stream reserves the whole batch and holds one permit per frame.
	if rows, err := w.MarkPendingBatchOwned(oldCtx, ids, "old-stream"); err != nil || rows != 3 {
		t.Fatalf("old stream reserve = %d, %v", rows, err)
	}
	for range ids {
		if err := acquireTelemetryPermit(oldCtx); err != nil {
			t.Fatalf("old stream acquire: %v", err)
		}
	}
	// One frame reaches its terminal state before the stream breaks.
	if err := a.handleTelemetryAck(oldCtx, &agentv1.TelemetryAck{Seq: ids[0], Status: agentv1.TelemetryAck_STATUS_OK}); err != nil {
		t.Fatalf("old stream terminal ACK: %v", err)
	}
	waitForPermitDepth(t, oldWindow, 2)

	// Stream teardown returns only the still-pending rows to the retry queue
	// and their permits are returned with them, leaking no quota.
	requeued, err := w.RequeuePendingOwner(context.Background(), "old-stream")
	if err != nil || requeued != 2 {
		t.Fatalf("teardown requeue = %d, %v; want two pending peers", requeued, err)
	}
	for range requeued {
		releaseTelemetryPermit(oldCtx)
	}
	waitForPermitDepth(t, oldWindow, 0)

	// The new stream re-reserves one surviving row and holds its own permit.
	if rows, err := w.MarkPendingBatchOwned(newCtx, []uint64{ids[1]}, "new-stream"); err != nil || rows != 1 {
		t.Fatalf("new stream reserve = %d, %v", rows, err)
	}
	if err := acquireTelemetryPermit(newCtx); err != nil {
		t.Fatalf("new stream acquire: %v", err)
	}

	// The old stream's late ACK cannot touch a row the new stream now owns.
	if err := a.handleTelemetryAck(oldCtx, &agentv1.TelemetryAck{Seq: ids[1], Status: agentv1.TelemetryAck_STATUS_OK}); !errors.Is(err, wal.ErrTelemetryAckConflict) {
		t.Fatalf("old-stream ACK against re-owned row = %v, want conflict", err)
	}
	if depth := len(newWindow.permits); depth != 1 {
		t.Fatalf("rejected cross-owner ACK altered new-stream quota: depth=%d", depth)
	}
	// A late ACK for a row that returned to written is also a conflict, not a
	// delivery.
	if err := a.handleTelemetryAck(oldCtx, &agentv1.TelemetryAck{Seq: ids[2], Status: agentv1.TelemetryAck_STATUS_OK}); !errors.Is(err, wal.ErrTelemetryAckConflict) {
		t.Fatalf("old-stream ACK against written row = %v, want conflict", err)
	}
	// A duplicate ACK for the already-delivered terminal row stays idempotent
	// even though its owner was cleared at teardown, and never moves quota.
	if err := a.handleTelemetryAck(oldCtx, &agentv1.TelemetryAck{Seq: ids[0], Status: agentv1.TelemetryAck_STATUS_OK}); err != nil {
		t.Fatalf("duplicate terminal ACK from old stream: %v", err)
	}
	if depth := len(oldWindow.permits); depth != 0 {
		t.Fatalf("duplicate terminal ACK altered old-stream quota: depth=%d", depth)
	}

	// The new stream's own ACK settles the re-owned row and releases its permit.
	if err := a.handleTelemetryAck(newCtx, &agentv1.TelemetryAck{Seq: ids[1], Status: agentv1.TelemetryAck_STATUS_OK}); err != nil {
		t.Fatalf("new stream terminal ACK: %v", err)
	}
	waitForPermitDepth(t, newWindow, 0)

	// Final durable state: two delivered, one still written, nothing pending.
	entries, err := w.ReadUndelivered(context.Background(), 10)
	if err != nil || len(entries) != 1 || uint64(entries[0].ID) != ids[2] {
		t.Fatalf("retry queue = %#v, %v; want only sequence %d", entries, err, ids[2])
	}
	if outstanding, err := w.CountOutstanding(context.Background()); err != nil || outstanding != 1 {
		t.Fatalf("outstanding = %d, %v; want one written peer", outstanding, err)
	}
}
