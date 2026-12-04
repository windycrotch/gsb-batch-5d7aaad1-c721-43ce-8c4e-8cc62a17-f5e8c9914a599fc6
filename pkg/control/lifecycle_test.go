package control

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Glimesh/waveguide/pkg/types"
)

// waitFor polls cond until it is true or the deadline passes.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func mustStart(t *testing.T, ctrl *Control, channelID types.ChannelID) *Stream {
	t.Helper()

	stream, err := ctrl.StartStream(channelID)
	if err != nil {
		t.Fatalf("StartStream(%d): %v", channelID, err)
	}
	return stream
}

func assertRemoved(t *testing.T, ctrl *Control, channelID types.ChannelID) {
	t.Helper()

	if _, err := ctrl.getStream(channelID); !errors.Is(err, errStreamRemoved) {
		t.Fatalf("channel %d should be removed from local state, got err=%v", channelID, err)
	}
}

// TestStopStreamConcurrentCallsNotifyOnce verifies that many simultaneous stop
// requests for one channel produce exactly one service end and one orchestrator
// stop, and that every other caller returns safely.
func TestStopStreamConcurrentCallsNotifyOnce(t *testing.T) {
	svc := newFakeService()
	or := newFakeOrchestrator()
	ctrl := testControl(t, svc, or, time.Hour)

	const channelID = types.ChannelID(42)
	mustStart(t, ctrl, channelID)

	// Hold the orchestrator stop so all stop callers pile up behind one attempt.
	stopGate := newGate()
	or.setStopGate(stopGate)

	const callers = 8
	var wg sync.WaitGroup
	errs := make([]error, callers)
	started := make(chan struct{}, callers)

	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			started <- struct{}{}
			errs[i] = ctrl.StopStream(channelID)
		}(i)
	}

	// Wait for every caller to have entered StopStream, then let the single
	// winning attempt proceed.
	for i := 0; i < callers; i++ {
		<-started
	}
	<-stopGate.entered
	stopGate.open()
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: unexpected error on concurrent stop: %v", i, err)
		}
	}

	if got := svc.endCount(); got != 1 {
		t.Fatalf("service EndStream calls = %d, want 1", got)
	}
	if got := or.stopCount(); got != 1 {
		t.Fatalf("orchestrator StopStream calls = %d, want 1", got)
	}
	assertRemoved(t, ctrl, channelID)
}

// TestStopStreamOrchestratorFailureRetry verifies that a failed orchestrator
// stop keeps the stream locally registered, and that a later retry completes
// teardown without repeating notifications that already succeeded.
func TestStopStreamOrchestratorFailureRetry(t *testing.T) {
	svc := newFakeService()
	or := newFakeOrchestrator()
	ctrl := testControl(t, svc, or, time.Hour)

	const channelID = types.ChannelID(7)
	stream := mustStart(t, ctrl, channelID)

	or.failNextStops(1)

	err := ctrl.StopStream(channelID)
	if err == nil {
		t.Fatal("expected first stop to fail when the orchestrator stop fails")
	}

	if _, getErr := ctrl.getStream(channelID); getErr != nil {
		t.Fatalf("stream must remain registered after failed orchestrator stop, got %v", getErr)
	}
	if stream.Stopped() {
		t.Fatal("stream must not report stopped while remote teardown is incomplete")
	}
	if got := svc.endCount(); got != 1 {
		t.Fatalf("service EndStream calls = %d, want 1", got)
	}
	if got := or.stopCount(); got != 1 {
		t.Fatalf("orchestrator StopStream calls = %d, want 1 (failed attempt)", got)
	}

	// Retry: the service stream is already ended, so only the orchestrator
	// stop is retried, and local cleanup completes afterwards.
	if err := ctrl.StopStream(channelID); err != nil {
		t.Fatalf("retry after orchestrator failure: %v", err)
	}

	if got := svc.endCount(); got != 1 {
		t.Fatalf("service EndStream calls after retry = %d, want 1 (must not repeat)", got)
	}
	if got := or.stopCount(); got != 2 {
		t.Fatalf("orchestrator StopStream calls after retry = %d, want 2", got)
	}
	if !stream.Stopped() {
		t.Fatal("stream should be stopped after successful retry")
	}
	assertRemoved(t, ctrl, channelID)

	// Further stops are safe and produce no more notifications.
	if err := ctrl.StopStream(channelID); err != nil {
		t.Fatalf("stop after successful teardown: %v", err)
	}
	if got := svc.endCount(); got != 1 {
		t.Fatalf("service EndStream calls after duplicate stop = %d, want 1", got)
	}
	if got := or.stopCount(); got != 2 {
		t.Fatalf("orchestrator StopStream calls after duplicate stop = %d, want 2", got)
	}
}

// TestStopStreamRepeatedCallsNotifyOnce covers plain repeated (non-concurrent)
// stops of the same running channel.
func TestStopStreamRepeatedCallsNotifyOnce(t *testing.T) {
	svc := newFakeService()
	or := newFakeOrchestrator()
	ctrl := testControl(t, svc, or, time.Hour)

	const channelID = types.ChannelID(11)
	mustStart(t, ctrl, channelID)

	for i := 0; i < 5; i++ {
		if err := ctrl.StopStream(channelID); err != nil {
			t.Fatalf("stop call %d: %v", i, err)
		}
	}

	if got := svc.endCount(); got != 1 {
		t.Fatalf("service EndStream calls = %d, want 1", got)
	}
	if got := or.stopCount(); got != 1 {
		t.Fatalf("orchestrator StopStream calls = %d, want 1", got)
	}
	assertRemoved(t, ctrl, channelID)
}

// TestHeartbeatExitsBeforeStreamRemoval verifies the heartbeat goroutine
// receives its termination signal and exits before the stream is taken out of
// local state, and does not send further heartbeats afterwards.
func TestHeartbeatExitsBeforeStreamRemoval(t *testing.T) {
	svc := newFakeService()
	or := newFakeOrchestrator()
	ctrl := testControl(t, svc, or, 2*time.Millisecond)

	const channelID = types.ChannelID(3)
	stream := mustStart(t, ctrl, channelID)

	// Let a few heartbeats run so we know the goroutine is live.
	waitFor(t, time.Second, "heartbeats to be sent", func() bool {
		return svc.metadataCount() >= 3
	})

	// Hold the orchestrator stop. The heartbeat must already have exited by the
	// time remote teardown is attempted, i.e. before local removal.
	stopGate := newGate()
	or.setStopGate(stopGate)

	stopResult := make(chan error, 1)
	go func() { stopResult <- ctrl.StopStream(channelID) }()

	<-stopGate.entered

	select {
	case <-stream.heartbeatDone:
	default:
		t.Fatal("heartbeat goroutine must exit before the stream is removed")
	}
	if _, err := ctrl.getStream(channelID); err != nil {
		t.Fatalf("stream should still be registered while orchestrator stop is in flight: %v", err)
	}

	stopGate.open()
	if err := <-stopResult; err != nil {
		t.Fatalf("StopStream: %v", err)
	}
	assertRemoved(t, ctrl, channelID)

	// No heartbeat or metadata may be sent for a channel that has been removed.
	beforeHeartbeats := or.heartbeatCount()
	beforeMetadata := svc.metadataCount()
	time.Sleep(20 * time.Millisecond)
	if got := or.heartbeatCount(); got != beforeHeartbeats {
		t.Fatalf("orchestrator heartbeats after removal = %d, want %d", got, beforeHeartbeats)
	}
	if got := svc.metadataCount(); got != beforeMetadata {
		t.Fatalf("metadata updates after removal = %d, want %d", got, beforeMetadata)
	}
}

// TestStopDuringStartup verifies a stop request that races StartStream still
// results in exactly one service end and orchestrator stop.
func TestStopDuringStartup(t *testing.T) {
	svc := newFakeService()
	or := newFakeOrchestrator()
	ctrl := testControl(t, svc, or, time.Hour)

	startGate := newGate()
	svc.startGate = startGate

	const channelID = types.ChannelID(21)

	startResult := make(chan *Stream, 1)
	startErr := make(chan error, 1)
	go func() {
		stream, err := ctrl.StartStream(channelID)
		if err != nil {
			startErr <- err
			return
		}
		startResult <- stream
	}()

	<-startGate.entered

	stopResult := make(chan error, 1)
	go func() { stopResult <- ctrl.StopStream(channelID) }()

	// Give the stop time to observe the stream and wait on startup.
	time.Sleep(10 * time.Millisecond)

	startGate.open()

	select {
	case err := <-startErr:
		t.Fatalf("StartStream failed: %v", err)
	case <-startResult:
	case <-time.After(time.Second):
		t.Fatal("StartStream did not finish")
	}

	if err := <-stopResult; err != nil {
		t.Fatalf("StopStream during startup: %v", err)
	}

	if got := svc.endCount(); got != 1 {
		t.Fatalf("service EndStream calls = %d, want 1", got)
	}
	if got := or.stopCount(); got != 1 {
		t.Fatalf("orchestrator StopStream calls = %d, want 1", got)
	}
	assertRemoved(t, ctrl, channelID)
}

// TestShutdownStopsLiveStreamsOnly verifies shutdown walks every live channel
// through the normal stop flow and does not re-notify channels already stopped.
func TestShutdownStopsLiveStreamsOnly(t *testing.T) {
	svc := newFakeService()
	or := newFakeOrchestrator()
	ctrl := testControl(t, svc, or, time.Hour)

	channels := []types.ChannelID{1, 2, 3, 4}
	for _, ch := range channels {
		mustStart(t, ctrl, ch)
	}

	// Stop one channel beforehand; shutdown must not notify it again.
	if err := ctrl.StopStream(channels[0]); err != nil {
		t.Fatalf("pre-shutdown stop: %v", err)
	}
	if got := or.stopCount(); got != 1 {
		t.Fatalf("orchestrator StopStream calls before shutdown = %d, want 1", got)
	}

	ctrl.Shutdown()

	if got := svc.endCount(); got != len(channels) {
		t.Fatalf("service EndStream calls = %d, want %d", got, len(channels))
	}
	if got := or.stopCount(); got != len(channels) {
		t.Fatalf("orchestrator StopStream calls = %d, want %d", got, len(channels))
	}

	for _, ch := range channels {
		assertRemoved(t, ctrl, ch)
	}

	// Shutdown is idempotent: a second call must not notify anything.
	ctrl.Shutdown()
	if got := or.stopCount(); got != len(channels) {
		t.Fatalf("orchestrator StopStream calls after second shutdown = %d, want %d", got, len(channels))
	}
}

// TestConcurrentStopsDuringOrchestratorOutage verifies that while the
// orchestrator is failing, concurrent stop callers all report the failure,
// never leave the channel half-removed, and a later retry after recovery
// completes cleanup.
func TestConcurrentStopsDuringOrchestratorOutage(t *testing.T) {
	svc := newFakeService()
	or := newFakeOrchestrator()
	ctrl := testControl(t, svc, or, time.Hour)

	const channelID = types.ChannelID(55)
	mustStart(t, ctrl, channelID)

	or.mu.Lock()
	or.stopErrAlways = errFakeOrchestratorStop
	or.mu.Unlock()

	// Hold the failing stop so every caller piles up behind one attempt.
	stopGate := newGate()
	or.setStopGate(stopGate)

	const callers = 4
	var wg sync.WaitGroup
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = ctrl.StopStream(channelID)
		}(i)
	}

	<-stopGate.entered
	stopGate.open()
	wg.Wait()

	for i, err := range errs {
		if err == nil {
			t.Fatalf("caller %d: expected a stop failure while the orchestrator is down", i)
		}
	}

	if _, err := ctrl.getStream(channelID); err != nil {
		t.Fatalf("stream must remain registered after failed stop: %v", err)
	}
	if got := svc.endCount(); got != 1 {
		t.Fatalf("service EndStream calls = %d, want 1 (already-ended step is not repeated)", got)
	}

	// Recover the orchestrator and retry; cleanup must now complete.
	or.mu.Lock()
	or.stopErrAlways = nil
	or.mu.Unlock()

	if err := ctrl.StopStream(channelID); err != nil {
		t.Fatalf("retry after orchestrator recovery: %v", err)
	}
	assertRemoved(t, ctrl, channelID)
	if got := svc.endCount(); got != 1 {
		t.Fatalf("service EndStream calls after retry = %d, want 1", got)
	}
}

// TestStartFailureCleansUp verifies a partially started stream is removed and
// the service-side stream is ended when the orchestrator rejects the start.
func TestStartFailureCleansUp(t *testing.T) {
	svc := newFakeService()
	or := newFakeOrchestrator()
	ctrl := testControl(t, svc, or, time.Hour)

	or.startErr = fmt.Errorf("orchestrator unavailable")

	const channelID = types.ChannelID(99)
	if _, err := ctrl.StartStream(channelID); err == nil {
		t.Fatal("expected StartStream to fail when the orchestrator rejects the start")
	}

	if got := svc.endCount(); got != 1 {
		t.Fatalf("service EndStream calls = %d, want 1 to clean up the started stream", got)
	}
	if got := or.stopCount(); got != 0 {
		t.Fatalf("orchestrator StopStream calls = %d, want 0 (start was rejected)", got)
	}
	assertRemoved(t, ctrl, channelID)
}
