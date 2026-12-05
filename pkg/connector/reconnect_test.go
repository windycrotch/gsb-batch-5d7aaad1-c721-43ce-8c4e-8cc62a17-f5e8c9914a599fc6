package connector

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exsync"
	"go.mau.fi/whatsmeow"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/cookies"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
	"go.mau.fi/mautrix-meta/pkg/metaid"
)

// fakeSender records every bridge state handed to the outward queue.
type fakeSender struct {
	mu     sync.Mutex
	states []status.BridgeState
}

func (f *fakeSender) Send(state status.BridgeState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states = append(f.states, state)
}

func (f *fakeSender) last() status.BridgeState {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.states) == 0 {
		return status.BridgeState{}
	}
	return f.states[len(f.states)-1]
}

func (f *fakeSender) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.states)
}

// fakeStateStore is a controllable reconnection-state cache. Writes can be made to
// fail or hang so the disconnect path can be tested for non-blocking behaviour.
type fakeStateStore struct {
	mu        sync.Mutex
	puts      [][]byte
	deletes   int
	putErr    error
	putGate   chan struct{} // if non-nil, PutReconnectionState blocks until closed
	deleteErr error
}

func (s *fakeStateStore) PutReconnectionState(ctx context.Context, _ networkid.UserLoginID, state json.RawMessage) error {
	if s.putGate != nil {
		select {
		case <-s.putGate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if s.putErr != nil {
		return s.putErr
	}
	s.mu.Lock()
	s.puts = append(s.puts, state)
	s.mu.Unlock()
	return nil
}

func (s *fakeStateStore) DeleteReconnectionState(_ context.Context, _ networkid.UserLoginID) error {
	s.mu.Lock()
	s.deletes++
	s.mu.Unlock()
	return s.deleteErr
}

func (s *fakeStateStore) putCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.puts)
}

func (s *fakeStateStore) deleteCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deletes
}

// newTestClient builds a MetaClient with only the fields needed by the reconnect
// and state code. No network client, database or bridge is constructed.
func newTestClient(t *testing.T, sender bridgeStateSender, store reconnectStateStore) *MetaClient {
	t.Helper()
	c := &MetaClient{
		LoginMeta:               &metaid.UserLoginMetadata{Platform: 0},
		Main:                    &MetaConnector{Config: Config{CacheConnectionState: true}},
		UserLogin:               &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "test"}, Log: zerolog.Nop()},
		parsedTablesWake:        make(chan struct{}, 1),
		testReconnectStateStore: store,
	}
	c.connState = newConnectionState(sender)
	c.connectWaiter = exsync.NewEvent()
	c.e2eeConnectWaiter = exsync.NewEvent()
	return c
}

func TestMergeBridgeStatesMainConnectedWithE2EEFailure(t *testing.T) {
	waErr := status.BridgeState{
		StateEvent: status.StateUnknownError,
		Error:      WAConnectError,
		Info:       map[string]any{"go_error": "e2ee socket refused"},
	}
	got := mergeBridgeStates(
		status.BridgeState{StateEvent: status.StateConnected},
		status.BridgeState{StateEvent: status.StateConnected},
		waErr,
	)
	if got.StateEvent != status.StateConnected {
		t.Fatalf("main connection should stay connected, got %s", got.StateEvent)
	}
	if got.Error != WAConnectError {
		t.Fatalf("e2ee error should be preserved, got %q", got.Error)
	}
	if got.Info["go_error"] != "e2ee socket refused" {
		t.Fatalf("e2ee error info should be preserved, got %#v", got.Info)
	}
}

func TestMergeBridgeStatesDoesNotTurnE2EEFailureIntoBadCredentials(t *testing.T) {
	got := mergeBridgeStates(
		status.BridgeState{StateEvent: status.StateConnected},
		status.BridgeState{StateEvent: status.StateConnected},
		status.BridgeState{StateEvent: status.StateBadCredentials, Error: WAConnectError},
	)
	if got.StateEvent == status.StateBadCredentials {
		t.Fatal("an encrypted-connection failure must not invalidate the whole login")
	}
	if got.StateEvent != status.StateConnected || got.Error != WAConnectError {
		t.Fatalf("expected connected+error, got %s/%q", got.StateEvent, got.Error)
	}
}

func TestMergeBridgeStatesPropagatesMainError(t *testing.T) {
	got := mergeBridgeStates(
		status.BridgeState{StateEvent: status.StateUnknownError, Error: MetaConnectError},
		status.BridgeState{StateEvent: status.StateConnected},
		status.BridgeState{StateEvent: status.StateConnected},
	)
	if got.StateEvent != status.StateUnknownError || got.Error != MetaConnectError {
		t.Fatalf("main error should win, got %s/%q", got.StateEvent, got.Error)
	}
}

func TestMergeBridgeStatesBothFailedPicksWorst(t *testing.T) {
	got := mergeBridgeStates(
		status.BridgeState{StateEvent: status.StateTransientDisconnect, Error: MetaTransientDisconnect},
		status.BridgeState{StateEvent: status.StateTransientDisconnect},
		status.BridgeState{StateEvent: status.StateUnknownError, Error: WAConnectError},
	)
	if got.StateEvent != status.StateUnknownError {
		t.Fatalf("worst state should be reported, got %s", got.StateEvent)
	}
	if got.Error != WAConnectError {
		t.Fatalf("e2ee error should be preserved, got %q", got.Error)
	}
}

func TestMergeBridgeStatesNoMetaStateYet(t *testing.T) {
	got := mergeBridgeStates(
		status.BridgeState{StateEvent: status.StateConnecting},
		status.BridgeState{},
		status.BridgeState{StateEvent: status.StateUnknownError, Error: WAConnectError},
	)
	if got.StateEvent != status.StateConnecting {
		t.Fatalf("must not claim connected before the main connection reports, got %s", got.StateEvent)
	}
	if got.Error != WAConnectError {
		t.Fatalf("encrypted error should still be visible, got %q", got.Error)
	}
}

func TestConnectionStateRecordsBothSides(t *testing.T) {
	sender := &fakeSender{}
	cs := newConnectionState(sender)
	cs.SetMeta(status.BridgeState{StateEvent: status.StateConnected})
	cs.SetWA(status.BridgeState{StateEvent: status.StateUnknownError, Error: WAConnectError})

	if meta, wa := cs.snapshot(); meta.StateEvent != status.StateConnected || wa.StateEvent != status.StateUnknownError {
		t.Fatalf("states not recorded independently: meta=%s wa=%s", meta.StateEvent, wa.StateEvent)
	}
	mer := cs.Fill(status.BridgeState{StateEvent: status.StateConnected})
	if mer.StateEvent != status.StateConnected || mer.Error != WAConnectError {
		t.Fatalf("merged state should be connected with retained error, got %s/%q", mer.StateEvent, mer.Error)
	}
	cs.Clear()
	if meta, wa := cs.snapshot(); meta.StateEvent != "" || wa.StateEvent != "" {
		t.Fatal("clear should reset both states")
	}
}

func TestReconnectGateSerialises(t *testing.T) {
	g := &reconnectGate{}
	if !g.TryStart() {
		t.Fatal("first reconnect should start")
	}
	var concurrentStarted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if g.TryStart() {
				concurrentStarted.Add(1)
			}
		}()
	}
	wg.Wait()
	if concurrentStarted.Load() != 0 {
		t.Fatalf("concurrent reconnects must not start, got %d", concurrentStarted.Load())
	}
	g.Finish()
	if !g.TryStart() {
		t.Fatal("a new reconnect should start after the previous finished")
	}
	g.Finish()
}

func TestGenerationZeroIsValidInitially(t *testing.T) {
	gen := &connectionGeneration{}
	if !gen.IsCurrent(0) {
		t.Fatal("the initial generation must be current before any reconnect")
	}
	gen.Next()
	if gen.IsCurrent(0) {
		t.Fatal("the initial generation must be stale after a reconnect")
	}
}

func TestGenerationInvalidatesOldCallbacks(t *testing.T) {
	gen := &connectionGeneration{}
	old := gen.Next()
	current := gen.Next()
	if gen.IsCurrent(old) {
		t.Fatal("old generation must be stale")
	}
	if !gen.IsCurrent(current) {
		t.Fatal("latest generation must be current")
	}
	if gen.Next() != current+1 {
		t.Fatal("generation must monotonically advance")
	}
}

func TestFullReconnectIsSerialised(t *testing.T) {
	sender := &fakeSender{}
	store := &fakeStateStore{}
	c := newTestClient(t, sender, store)
	c.LoginMeta.Cookies = &cookies.Cookies{Platform: types.Facebook}
	c.connectLock.Lock() // keep the inner connect from running

	var started atomic.Int32
	var completed atomic.Int32
	release := make(chan struct{})
	c.Client = messagix.NewClient(&cookies.Cookies{Platform: types.Facebook}, zerolog.Nop(), &messagix.Config{})
	c.reconnectTestHook = func() {
		started.Add(1)
		<-release
		completed.Add(1)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.FullReconnect()
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if started.Load() != 1 {
		t.Fatalf("exactly one reconnect should run, got %d", started.Load())
	}
	if completed.Load() != 1 {
		t.Fatalf("reconnect should complete once, got %d", completed.Load())
	}
	c.connectLock.Unlock()
}

func TestDisconnectNotSaveWhenInitialTablePending(t *testing.T) {
	sender := &fakeSender{}
	store := &fakeStateStore{}
	c := newTestClient(t, sender, store)
	c.initialTableHandled.Store(false)
	raw := json.RawMessage(`{"x":1}`)

	c.persistStateOnDisconnect(raw)
	if store.putCount() != 0 {
		t.Fatalf("must not save state when the initial table is unhandled, saved %d", store.putCount())
	}
}

func TestDisconnectNotSaveWhenPendingInitialTable(t *testing.T) {
	sender := &fakeSender{}
	store := &fakeStateStore{}
	c := newTestClient(t, sender, store)
	c.initialTableHandled.Store(true) // flagged handled, but the table is still held
	c.initialTable.Store(&table.LSTable{})

	c.persistStateOnDisconnect(json.RawMessage(`{"x":1}`))
	if store.putCount() != 0 {
		t.Fatalf("must not save state while the initial table is still pending, saved %d", store.putCount())
	}
}

func TestDisconnectNotSaveWhenUnhandledTablesRemain(t *testing.T) {
	sender := &fakeSender{}
	store := &fakeStateStore{}
	c := newTestClient(t, sender, store)
	c.initialTableHandled.Store(true)
	c.unhandledTables.Store(2)
	raw := json.RawMessage(`{"x":1}`)

	c.persistStateOnDisconnect(raw)
	if store.putCount() != 0 {
		t.Fatalf("must not save state with unhandled tables, saved %d", store.putCount())
	}
}

func TestDisconnectSavesWhenClean(t *testing.T) {
	sender := &fakeSender{}
	store := &fakeStateStore{}
	c := newTestClient(t, sender, store)
	c.initialTableHandled.Store(true)
	raw := json.RawMessage(`{"x":1}`)

	c.persistStateOnDisconnect(raw)
	if store.putCount() != 1 {
		t.Fatalf("clean disconnect should save once, saved %d", store.putCount())
	}
}

func TestDisconnectSaveFailureDoesNotBlock(t *testing.T) {
	sender := &fakeSender{}
	store := &fakeStateStore{putErr: errors.New("cache write failed")}
	c := newTestClient(t, sender, store)
	c.initialTableHandled.Store(true)
	oldTimeout := reconnectStateSaveTimeout
	reconnectStateSaveTimeout = 50 * time.Millisecond
	defer func() { reconnectStateSaveTimeout = oldTimeout }()
	raw := json.RawMessage(`{"x":1}`)

	done := make(chan struct{})
	go func() {
		c.persistStateOnDisconnect(raw)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a failing cache save must not block the disconnect")
	}
	if store.putCount() != 0 {
		t.Fatal("failed save should not record anything")
	}
}

func TestDisconnectHangingStoreDoesNotBlock(t *testing.T) {
	sender := &fakeSender{}
	store := &fakeStateStore{putGate: make(chan struct{})}
	defer close(store.putGate)
	c := newTestClient(t, sender, store)
	c.initialTableHandled.Store(true)
	oldTimeout := reconnectStateSaveTimeout
	reconnectStateSaveTimeout = 50 * time.Millisecond
	defer func() { reconnectStateSaveTimeout = oldTimeout }()

	done := make(chan struct{})
	go func() {
		c.persistStateOnDisconnect(json.RawMessage(`{"x":1}`))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a hanging cache store must not block the disconnect")
	}
}

func TestLateMetaEventFromOldGenerationIsDropped(t *testing.T) {
	sender := &fakeSender{}
	c := newTestClient(t, sender, &fakeStateStore{})
	oldGen := c.reconnectGen.Next()
	c.reconnectGen.Next() // replace the connection
	table := &table.LSTable{}

	c.handleMetaEventForGeneration(context.Background(), oldGen, table)
	if c.unhandledTables.Load() != 0 {
		t.Fatal("a table from a stale generation must not be queued")
	}
	if sender.count() != 0 {
		t.Fatal("a stale event must not emit bridge state")
	}
}

func TestLateE2EEEventFromOldGenerationIsDropped(t *testing.T) {
	sender := &fakeSender{}
	c := newTestClient(t, sender, &fakeStateStore{})
	c.E2EEClient = &whatsmeowClientSentinel
	oldGen := c.e2eeReconnectGen.Next()
	c.e2eeReconnectGen.Next()

	if ok := c.e2eeEventHandlerForGeneration(oldGen, struct{}{}); ok {
		t.Fatal("stale e2ee event should report failure")
	}
	if sender.count() != 0 {
		t.Fatal("stale e2ee event must not emit bridge state")
	}
}

var whatsmeowClientSentinel = whatsmeow.Client{}

func TestConnectionStateE2EEDoesNotMaskHealthyMain(t *testing.T) {
	sender := &fakeSender{}
	cs := newConnectionState(sender)
	cs.SetMeta(status.BridgeState{StateEvent: status.StateConnected})
	cs.SetWA(status.BridgeState{StateEvent: status.StateUnknownError, Error: WAConnectError})

	last := sender.last()
	if last.StateEvent != status.StateConnected {
		t.Fatalf("encrypted failure must not turn the login into an error, got %s", last.StateEvent)
	}
	if last.Error != WAConnectError {
		t.Fatalf("encrypted failure must keep its error info, got %q", last.Error)
	}
	for _, st := range sender.states {
		if st.StateEvent == status.StateUnknownError {
			t.Fatalf("a raw encrypted error state leaked outward: %+v", st)
		}
	}
}

func TestConnectionStateConvergesAfterE2EERecovery(t *testing.T) {
	sender := &fakeSender{}
	cs := newConnectionState(sender)
	cs.SetMeta(status.BridgeState{StateEvent: status.StateConnected})
	cs.SetWA(status.BridgeState{StateEvent: status.StateUnknownError, Error: WAConnectError})
	if last := sender.last(); last.StateEvent != status.StateConnected || last.Error != WAConnectError {
		t.Fatalf("unexpected state before recovery: %+v", last)
	}
	// Main reconnects and the encrypted socket recovers: the login must converge to
	// a plain connected state instead of staying stuck on the old error.
	cs.SetMeta(status.BridgeState{StateEvent: status.StateConnected})
	cs.SetWA(status.BridgeState{StateEvent: status.StateConnected})
	if last := sender.last(); last.StateEvent != status.StateConnected || last.Error != "" {
		t.Fatalf("state did not converge after recovery: %+v", last)
	}
}

func TestClearTableStateDropsPreviousConnectionWork(t *testing.T) {
	c := newTestClient(t, &fakeSender{}, &fakeStateStore{})
	c.initialTable.Store(&table.LSTable{})
	c.initialTableHandled.Store(true)
	c.parsedTables = []*parsedTable{{Gen: 1}}
	c.unhandledTables.Store(3)

	c.clearTableState()

	if c.initialTable.Load() != nil || c.initialTableHandled.Load() || c.unhandledTables.Load() != 0 {
		t.Fatal("table bookkeeping from the old connection should be gone")
	}
	c.parsedTablesLock.Lock()
	n := len(c.parsedTables)
	c.parsedTablesLock.Unlock()
	if n != 0 {
		t.Fatalf("queued tables should be cleared, %d remain", n)
	}
}

func TestReconnectPreparationOrder(t *testing.T) {
	var mu sync.Mutex
	var order []string
	record := func(name string) {
		mu.Lock()
		order = append(order, name)
		mu.Unlock()
	}
	prep := reconnectPreparation{
		cancelConnectAttempt:    func() { record("cancel-connect") },
		cancelPeriodicReconnect: func() { record("cancel-periodic") },
		cancelE2EEReconnect:     func() { record("cancel-e2ee-timer") },
		clearConnectionState:    func() { record("clear-state") },
		clearCachedState:        func() error { record("clear-cache"); return nil },
	}
	prep.Run(zerolog.Nop())

	want := []string{"cancel-connect", "cancel-periodic", "cancel-e2ee-timer", "clear-state", "clear-cache"}
	if len(order) != len(want) {
		t.Fatalf("wrong number of steps: %v", order)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("hand-off order must cancel first and clear cache last, got %v", order)
		}
	}
}

func TestStaleE2EEReconnectIsNotArmed(t *testing.T) {
	c := newTestClient(t, &fakeSender{}, &fakeStateStore{})
	old := c.e2eeReconnectGen.Current()
	c.e2eeReconnectGen.Next()
	c.scheduleE2EEReconnect(old)
	if c.e2eeReconnectAttempts.Load() != 0 {
		t.Fatal("a stale generation must not arm an e2ee reconnect")
	}
	c.scheduleE2EEReconnect(c.e2eeReconnectGen.Current())
	if c.e2eeReconnectAttempts.Load() != 1 {
		t.Fatalf("current generation should arm a reconnect, attempts=%d", c.e2eeReconnectAttempts.Load())
	}
	if stop := c.stopE2EEReconnect.Swap(nil); stop != nil {
		(*stop)()
	}
}

func TestFullReconnectSerialisedHandOff(t *testing.T) {
	sender := &fakeSender{}
	store := &fakeStateStore{}
	c := newTestClient(t, sender, store)
	c.LoginMeta.Cookies = &cookies.Cookies{Platform: types.Facebook}
	c.Client = messagix.NewClient(&cookies.Cookies{Platform: types.Facebook}, zerolog.Nop(), &messagix.Config{})
	c.connState.SetMeta(status.BridgeState{StateEvent: status.StateConnected})
	c.connState.SetWA(status.BridgeState{StateEvent: status.StateUnknownError, Error: WAConnectError})

	hookRan := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	stop := context.CancelFunc(cancel)
	c.stopConnectAttempt.Store(&stop)
	c.reconnectTestHook = func() {
		// By the time we connect, the old attempt must be cancelled, the in-memory
		// state cleared and the cache dropped.
		if ctx.Err() == nil {
			t.Error("previous connect attempt was not cancelled before connecting")
		}
		// The hand-off resets both sides to CONNECTING; what must not survive is the
		// old CONNECTED/error state.
		if meta, wa := c.connState.snapshot(); meta.StateEvent != status.StateConnecting || wa.StateEvent != status.StateConnecting {
			t.Errorf("in-memory state not reset before connecting: meta=%+v wa=%+v", meta, wa)
		}
		if store.deleteCount() == 0 {
			t.Error("cached state was not cleared before connecting")
		}
		hookRan <- struct{}{}
	}
	c.connectLock.Lock()
	c.FullReconnect()
	c.connectLock.Unlock()
	select {
	case <-hookRan:
	case <-time.After(time.Second):
		t.Fatal("full reconnect hook never ran")
	}
	// After the hand-off (minus the connect) the outward state must say CONNECTING.
	if last := sender.last(); last.StateEvent != status.StateConnecting {
		t.Fatalf("expected CONNECTING after hand-off, got %+v", last)
	}
}
