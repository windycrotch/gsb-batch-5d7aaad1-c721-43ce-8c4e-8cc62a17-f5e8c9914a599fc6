// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package stun

import (
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// scriptedConnection is a local test Connection whose Write behavior can be
// controlled per attempt and per call. It never performs real network I/O.
type scriptedConnection struct {
	writeMu  sync.Mutex
	writeFn  func(attempt int) (int, error)
	attempt  int
	writeCnt int32
	// blockWrite, when non-nil, blocks retransmit writes until it is closed.
	blockWrite chan struct{}
	// retransmitStarted, when non-nil, is signaled once a retransmit write
	// (attempt > 0) begins.
	retransmitStarted chan struct{}
}

func newScriptedConnection(writeFn func(attempt int) (int, error)) *scriptedConnection {
	return &scriptedConnection{
		writeFn: writeFn,
	}
}

func (s *scriptedConnection) Write(b []byte) (int, error) {
	s.writeMu.Lock()
	attempt := s.attempt
	s.attempt++
	fn := s.writeFn
	block := s.blockWrite
	started := s.retransmitStarted
	s.writeMu.Unlock()
	atomic.AddInt32(&s.writeCnt, 1)
	if attempt > 0 && started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	// The initial write (attempt 0) always goes through; only retransmit
	// writes are blocked so a test can stall a retransmission mid-flight.
	if attempt > 0 && block != nil {
		<-block
	}
	if fn != nil {
		return fn(attempt)
	}

	return len(b), nil
}

func (s *scriptedConnection) Read([]byte) (int, error) {
	// No responses are delivered through this connection; keep the reader
	// goroutine idle until the client closes the connection.
	time.Sleep(time.Millisecond * 5)

	return 0, io.EOF
}

func (s *scriptedConnection) Close() error {
	return nil
}

func (s *scriptedConnection) writes() int32 { return atomic.LoadInt32(&s.writeCnt) }

// eventRecorder counts callbacks and delivers each one on the got channel.
type eventRecorder struct {
	calls int32
	got   chan Event
}

func newEventRecorder() *eventRecorder {
	return &eventRecorder{got: make(chan Event, 8)}
}

func (r *eventRecorder) handler(e Event) {
	if atomic.AddInt32(&r.calls, 1) > 1 {
		return
	}
	r.got <- e
}

func (r *eventRecorder) count() int32 { return atomic.LoadInt32(&r.calls) }

func (r *eventRecorder) wait(t *testing.T, timeout time.Duration) Event {
	t.Helper()
	select {
	case e := <-r.got:
		return e
	case <-time.After(timeout):
		t.Fatal("timed out waiting for transaction callback")

		return Event{}
	}
}

// assertNoCallback verifies that no callback arrives within the wait window.
func (r *eventRecorder) assertNoCallback(t *testing.T, wait time.Duration) {
	t.Helper()
	select {
	case e := <-r.got:
		t.Fatalf("unexpected callback: %#v", e)
	case <-time.After(wait):
	}
}

// fireTimeout drives the agent callback for id with a timeout event,
// mirroring Agent.Collect: the transaction is unregistered first (so the
// client can re-register the next attempt) and the handler runs afterwards.
func fireTimeout(a *Agent, id [TransactionIDSize]byte) {
	a.mux.Lock()
	if a.closed {
		a.mux.Unlock()

		return
	}
	_, exists := a.transactions[id]
	delete(a.transactions, id)
	h := a.handler
	a.mux.Unlock()
	if !exists || h == nil {
		return
	}
	go h(Event{TransactionID: id, Error: ErrTransactionTimeOut})
}

// fireResponse drives the agent callback for id carrying a response message,
// mirroring Agent.Process which unregisters the transaction before invoking
// the handler.
func fireResponse(a *Agent, id [TransactionIDSize]byte, m *Message) {
	a.mux.Lock()
	if a.closed {
		a.mux.Unlock()

		return
	}
	delete(a.transactions, id)
	h := a.handler
	a.mux.Unlock()
	h(Event{TransactionID: id, Message: m})
}

func testRequest(id [TransactionIDSize]byte) *Message {
	m := MustBuild(NewTransactionIDSetter(id), BindingRequest)

	return m
}

// TestRetransmitSucceedsExactlyOnce keeps the normal path behavior: while
// the client is open, an RTO timeout triggers a retransmit and the eventual
// success response still produces exactly one success callback.
func TestRetransmitSucceedsExactlyOnce(t *testing.T) {
	conn := newScriptedConnection(func(attempt int) (int, error) {
		return 0, nil
	})
	retransmitStarted := make(chan struct{}, 1)
	conn.retransmitStarted = retransmitStarted
	clock := &manualClock{current: time.Now()}
	collector := new(manualCollector)
	agent := NewAgent(nil)
	client, err := NewClient(conn,
		WithAgent(agent),
		WithClock(clock),
		WithCollector(collector),
		WithRTO(time.Millisecond),
	)
	assert.NoError(t, err)
	defer func() {
		assert.NoError(t, client.Close())
	}()

	id := NewTransactionID()
	rec := newEventRecorder()
	assert.NoError(t, client.Start(testRequest(id), rec.handler))

	// First RTO: trigger a retransmit and wait until its write starts so the
	// success response cannot overtake the retransmission.
	fireTimeout(agent, id)
	select {
	case <-retransmitStarted:
	case <-time.After(time.Second):
		t.Fatal("retransmit write never started")
	}
	// Second event is a successful response.
	response := MustBuild(NewTransactionIDSetter(id), BindingSuccess)
	response.Encode()
	go fireResponse(agent, id, response)

	event := rec.wait(t, time.Second)
	assert.NoError(t, event.Error, "retransmitted transaction should succeed")
	assert.Equal(t, id, event.TransactionID)
	// Give any stray duplicate callback a chance to surface.
	rec.assertNoCallback(t, 50*time.Millisecond)
	assert.Equal(t, int32(1), rec.count(), "exactly one callback expected")
	assert.Equal(t, int32(2), conn.writes(), "initial write plus one retransmit")
}

// TestRetransmitWriteErrorFinalizes ensures that a write failure during
// retransmission ends the transaction immediately with the write error,
// without waiting for the timeout, and leaves no residual record that would
// reject a subsequent transaction with the same id.
func TestRetransmitWriteErrorFinalizes(t *testing.T) {
	conn := newScriptedConnection(func(attempt int) (int, error) {
		if attempt == 0 {
			return 0, nil
		}

		return 0, io.ErrClosedPipe
	})
	clock := &manualClock{current: time.Now()}
	collector := new(manualCollector)
	agent := NewAgent(nil)
	client, err := NewClient(conn,
		WithAgent(agent),
		WithClock(clock),
		WithCollector(collector),
		WithRTO(time.Millisecond),
	)
	assert.NoError(t, err)
	defer func() {
		assert.NoError(t, client.Close())
	}()

	id := NewTransactionID()
	rec := newEventRecorder()
	assert.NoError(t, client.Start(testRequest(id), rec.handler))
	fireTimeout(agent, id)

	event := rec.wait(t, time.Second)
	assert.ErrorIs(t, event.Error, io.ErrClosedPipe, "write error must terminate the transaction")
	assert.Equal(t, int32(1), rec.count(), "exactly one callback expected")

	// The client record must be gone: the agent transaction was stopped and
	// no client transaction with this id remains.
	client.mux.RLock()
	_, stillRegistered := client.t[id]
	client.mux.RUnlock()
	assert.False(t, stillRegistered, "no residual client transaction expected")

	agent.mux.Lock()
	_, agentStillRegistered := agent.transactions[id]
	agent.mux.Unlock()
	assert.False(t, agentStillRegistered, "agent transaction must be stopped after write failure")

	rec.assertNoCallback(t, 50*time.Millisecond)
}

// TestCloseFinalizesInflightTransactions requires that Close reports a
// recognizable ErrClientClosed callback for every in-flight transaction and
// blocks Close until those callbacks have run.
func TestCloseFinalizesInflightTransactions(t *testing.T) {
	conn := newScriptedConnection(nil)
	clock := &manualClock{current: time.Now()}
	collector := new(manualCollector)
	agent := NewAgent(nil)
	client, err := NewClient(conn,
		WithAgent(agent),
		WithClock(clock),
		WithCollector(collector),
	)
	assert.NoError(t, err)

	const count = 25
	recorders := make([]*eventRecorder, count)
	for i := range count {
		recorders[i] = newEventRecorder()
		assert.NoError(t, client.Start(testRequest(NewTransactionID()), recorders[i].handler))
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- client.Close()
	}()

	// Close must not return before every in-flight transaction was notified.
	for i, rec := range recorders {
		event := rec.wait(t, time.Second)
		assert.ErrorIs(t, event.Error, ErrClientClosed, "[%d] close error expected", i)
		assert.Equal(t, int32(1), rec.count(), "[%d] exactly one callback expected", i)
	}
	select {
	case closeErr := <-closeDone:
		assert.NoError(t, closeErr)
	case <-time.After(time.Second):
		t.Fatal("Close did not return after finalizing transactions")
	}

	// After Close, starting a new transaction must fail with ErrClientClosed.
	err = client.Start(testRequest(NewTransactionID()), NoopHandler())
	assert.ErrorIs(t, err, ErrClientClosed)
}

// TestCloseDuringBlockedRetransmit races Close against a retransmit that is
// blocked inside Write. There must be no duplicate or lost callback and no
// write to an already returned (pooled) transaction. During the write the
// transaction is registered in the client map, so Close sweeps it and
// delivers the recognizable ErrClientClosed callback; unblocking the write
// afterwards must not produce a second callback.
func TestCloseDuringBlockedRetransmit(t *testing.T) {
	release := make(chan struct{})
	conn := newScriptedConnection(nil)
	conn.blockWrite = release
	clock := &manualClock{current: time.Now()}
	collector := new(manualCollector)
	agent := NewAgent(nil)
	client, err := NewClient(conn,
		WithAgent(agent),
		WithClock(clock),
		WithCollector(collector),
	)
	assert.NoError(t, err)

	id := NewTransactionID()
	rec := newEventRecorder()
	assert.NoError(t, client.Start(testRequest(id), rec.handler))

	// Drive an RTO so the retransmit enters Write and blocks there.
	fireTimeout(agent, id)
	assert.Eventually(t, func() bool {
		return conn.writes() == 2
	}, time.Second, time.Millisecond)

	// Close while the retransmit write is blocked. The transaction is
	// registered in the map, so Close finalizes it with the close error and
	// returns without waiting on the blocked write.
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- client.Close()
	}()

	event := rec.wait(t, 2*time.Second)
	assert.ErrorIs(t, event.Error, ErrClientClosed, "close must finish the in-flight transaction")
	assert.Equal(t, int32(1), rec.count(), "exactly one callback expected")

	select {
	case closeErr := <-closeDone:
		assert.NoError(t, closeErr)
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return")
	}

	// Unblock the stalled write after Close returned: the retransmit
	// goroutine must observe the closed client and unwind without touching
	// the already returned transaction or firing another callback.
	close(release)
	rec.assertNoCallback(t, 100*time.Millisecond)
	assert.Equal(t, int32(1), rec.count(), "no second callback after the write unwinds")

	// A new Start after Close must be rejected.
	assert.ErrorIs(t, client.Start(testRequest(NewTransactionID()), NoopHandler()), ErrClientClosed)
}

// TestLateResponseAfterTerminationIgnored ensures that a response arriving
// after the transaction already terminated (write failure here) never
// reaches the user callback a second time.
func TestLateResponseAfterTerminationIgnored(t *testing.T) {
	conn := newScriptedConnection(func(attempt int) (int, error) {
		if attempt == 0 {
			return 0, nil
		}

		return 0, io.ErrClosedPipe
	})
	clock := &manualClock{current: time.Now()}
	collector := new(manualCollector)
	agent := NewAgent(nil)
	client, err := NewClient(conn,
		WithAgent(agent),
		WithClock(clock),
		WithCollector(collector),
	)
	assert.NoError(t, err)
	defer func() {
		assert.NoError(t, client.Close())
	}()

	id := NewTransactionID()
	rec := newEventRecorder()
	assert.NoError(t, client.Start(testRequest(id), rec.handler))
	fireTimeout(agent, id)

	event := rec.wait(t, time.Second)
	assert.ErrorIs(t, event.Error, io.ErrClosedPipe)
	assert.Equal(t, int32(1), rec.count())

	// A late success response for the same, now terminated transaction.
	// Drive it through the client callback path directly (the agent already
	// unregistered and stopped it during the write-failure cleanup).
	response := MustBuild(NewTransactionIDSetter(id), BindingSuccess)
	response.Encode()
	client.handleAgentCallback(Event{TransactionID: id, Message: response})
	rec.assertNoCallback(t, 100*time.Millisecond)
	assert.Equal(t, int32(1), rec.count(), "late response must not trigger another callback")
}

// TestLateResponseAfterCloseIgnored ensures responses arriving after the
// client closed are fully dropped.
func TestLateResponseAfterCloseIgnored(t *testing.T) {
	conn := newScriptedConnection(nil)
	clock := &manualClock{current: time.Now()}
	collector := new(manualCollector)
	agent := NewAgent(nil)
	client, err := NewClient(conn,
		WithAgent(agent),
		WithClock(clock),
		WithCollector(collector),
	)
	assert.NoError(t, err)

	id := NewTransactionID()
	rec := newEventRecorder()
	assert.NoError(t, client.Start(testRequest(id), rec.handler))
	assert.NoError(t, client.Close())

	event := rec.wait(t, time.Second)
	assert.ErrorIs(t, event.Error, ErrClientClosed)

	// The agent is closed and drops Process; emulate a late event directly
	// against the client callback path to verify it is ignored.
	client.handleAgentCallback(Event{TransactionID: id, Error: nil})
	rec.assertNoCallback(t, 100*time.Millisecond)
	assert.Equal(t, int32(1), rec.count())
}

// TestStartAfterCloseReturnsErrClientClosed covers the explicit acceptance
// requirement that a Start following Close returns ErrClientClosed.
func TestStartAfterCloseReturnsErrClientClosed(t *testing.T) {
	conn := newScriptedConnection(nil)
	client, err := NewClient(conn,
		WithClock(&manualClock{current: time.Now()}),
		WithCollector(new(manualCollector)),
	)
	assert.NoError(t, err)
	assert.NoError(t, client.Close())

	err = client.Start(testRequest(NewTransactionID()), NoopHandler())
	assert.ErrorIs(t, err, ErrClientClosed)

	// Indications are rejected as well.
	assert.ErrorIs(t, client.Indicate(testRequest(NewTransactionID())), ErrClientClosed)
}

// TestNoRetransmitStillNoRetransmit guards the existing WithNoRetransmit
// behavior: no second write happens and the transaction ends on timeout.
func TestNoRetransmitStillNoRetransmit(t *testing.T) {
	conn := newScriptedConnection(nil)
	clock := &manualClock{current: time.Now()}
	collector := new(manualCollector)
	agent := NewAgent(nil)
	client, err := NewClient(conn,
		WithAgent(agent),
		WithClock(clock),
		WithCollector(collector),
		WithRTO(time.Millisecond),
		WithNoRetransmit,
	)
	assert.NoError(t, err)
	defer func() {
		assert.NoError(t, client.Close())
	}()

	id := NewTransactionID()
	rec := newEventRecorder()
	assert.NoError(t, client.Start(testRequest(id), rec.handler))
	fireTimeout(agent, id)

	event := rec.wait(t, time.Second)
	assert.ErrorIs(t, event.Error, ErrTransactionTimeOut)
	assert.Equal(t, int32(1), rec.count())
	assert.Equal(t, int32(1), conn.writes(), "no retransmit write expected")
	rec.assertNoCallback(t, 50*time.Millisecond)
}

// TestCloseAndRetransmitRepeated exercises the close/retransmit race over
// many iterations under the race detector to surface data races or
// double-pooling of a transaction.
func TestCloseAndRetransmitRepeated(t *testing.T) {
	for range 50 {
		release := make(chan struct{})
		conn := newScriptedConnection(nil)
		conn.blockWrite = release
		clock := &manualClock{current: time.Now()}
		collector := new(manualCollector)
		agent := NewAgent(nil)
		client, err := NewClient(conn,
			WithAgent(agent),
			WithClock(clock),
			WithCollector(collector),
		)
		assert.NoError(t, err)

		id := NewTransactionID()
		rec := newEventRecorder()
		assert.NoError(t, client.Start(testRequest(id), rec.handler))
		fireTimeout(agent, id)

		assert.Eventually(t, func() bool {
			return conn.writes() == 2
		}, time.Second, time.Millisecond)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			close(release)
		}()
		go func() {
			defer wg.Done()
			_ = client.Close()
		}()
		wg.Wait()

		event := rec.wait(t, 2*time.Second)
		assert.ErrorIs(t, event.Error, ErrClientClosed,
			"unexpected terminal error: %v", event.Error)
		assert.Equal(t, int32(1), rec.count(), "exactly one callback expected")
		// release and Close raced above; give any late work a chance to show
		// up as a forbidden second callback.
		rec.assertNoCallback(t, 30*time.Millisecond)
	}
}
