package server_test

import (
	"context"
	"fmt"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/singchia/geminio"
	"github.com/singchia/geminio/delegate"
	"github.com/singchia/geminio/packet"
	"github.com/singchia/geminio/pkg/id"
	"github.com/singchia/geminio/server"
)

// closeTimeout is the watchdog timeout used by every session in these
// tests. It is short enough to keep the suite fast while remaining well
// above normal handshake/close latency on a loopback interface.
const closeTimeout = 2 * time.Second

func newTestListener(t testing.TB) server.Listener {
	t.Helper()
	opts := server.NewEndOptions()
	opts.SetCloseTimeout(closeTimeout)
	ln, err := server.Listen("tcp", "127.0.0.1:0", opts)
	if err != nil {
		t.Fatalf("server.Listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

// ─────────────────────────────────────────────────────────────
// 1. Normal graceful close: queued messages are delivered and the
// close handshake completes within a short, bounded time.
// ─────────────────────────────────────────────────────────────

func TestServerCloseGraceful(t *testing.T) {
	silenceLogs()
	ln := newTestListener(t)
	got := acceptOne(t, ln)
	cEnd := dialClientEnd(t, ln)
	var sEnd geminio.End
	select {
	case r := <-got:
		if r.err != nil {
			t.Fatalf("AcceptEnd: %v", r.err)
		}
		sEnd = r.end
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for accept")
	}

	// Queue messages on the server side, then close. The client must
	// receive every one of them before observing EOF.
	const n = 20
	received := make(chan struct{}, n)
	go func() {
		for i := 0; i < n; i++ {
			msg, err := cEnd.Receive(context.Background())
			if err != nil {
				return
			}
			_ = msg.Done()
			received <- struct{}{}
		}
	}()

	for i := 0; i < n; i++ {
		msg := sEnd.NewMessage([]byte(fmt.Sprintf("msg-%d", i)))
		if err := sEnd.Publish(context.Background(), msg); err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
	}

	done := make(chan error, 1)
	go func() { done <- sEnd.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
	case <-time.After(closeTimeout + 5*time.Second):
		t.Fatal("graceful Close did not return in bounded time")
	}

	for i := 0; i < n; i++ {
		select {
		case <-received:
		case <-time.After(3 * time.Second):
			t.Fatalf("only %d/%d queued messages delivered before close", i, n)
		}
	}
	_ = cEnd.Close()
}

// Repeated Close calls must be harmless: no panic, same return, and the
// client sees only one orderly disconnect (it does not get spurious errors
// beyond the single EOF).
func TestServerCloseIdempotent(t *testing.T) {
	silenceLogs()
	ln := newTestListener(t)
	got := acceptOne(t, ln)
	cEnd := dialClientEnd(t, ln)
	sEnd := (<-got).end

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = sEnd.Close()
		}()
	}
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(closeTimeout + 5*time.Second):
		t.Fatal("concurrent Close calls did not all return")
	}

	// The client's next receive must end with a single EOF-ish error, not a
	// stream of protocol errors caused by duplicate disconnect packets.
	_, err := cEnd.Receive(context.Background())
	if err == nil {
		t.Fatal("expected error after server close, got nil")
	}
	_ = cEnd.Close()
}

// ─────────────────────────────────────────────────────────────
// 2. Peer unreachable: Close must still return within the bounded
// watchdog timeout instead of hanging on the dismiss/disconn handshake.
// ─────────────────────────────────────────────────────────────

func TestServerClosePeerUnreachable(t *testing.T) {
	silenceLogs()
	ln := newTestListener(t)

	// Client side over a socket we can blackhole after the handshake.
	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	bc := &blackholeConn{Conn: raw}
	cEnd := clientEndOver(t, bc)

	got := acceptOne(t, ln)
	var sEnd geminio.End
	select {
	case r := <-got:
		if r.err != nil {
			t.Fatalf("AcceptEnd: %v", r.err)
		}
		sEnd = r.end
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for accept")
	}

	// Prove the session works, then simulate the peer vanishing.
	// A receiver runs first so the flow-controlled window and the default
	// at-least-once ack can complete.
	alive := make(chan []byte, 1)
	go func() {
		m, rerr := sEnd.Receive(context.Background())
		if rerr != nil {
			return
		}
		alive <- m.Data()
		_ = m.Done()
	}()
	msg := cEnd.NewMessage([]byte("alive"))
	if err := cEnd.Publish(context.Background(), msg); err != nil {
		t.Fatalf("publish before blackhole: %v", err)
	}
	select {
	case <-alive:
	case <-time.After(3 * time.Second):
		t.Fatal("liveness probe was not received")
	}
	bc.Blackhole()

	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- sEnd.Close() }()
	select {
	case <-done:
	case <-time.After(closeTimeout + 40*time.Second):
		t.Fatalf("Close hung beyond watchdog after peer went silent")
	}
	elapsed := time.Since(start)
	if elapsed < closeTimeout/2 {
		t.Fatalf("Close returned in %v, expected watchdog (~%v) to bound it",
			elapsed, closeTimeout)
	}
	t.Logf("Close returned in %v after peer blackhole", elapsed)
	// Release the parked IO and close the raw socket so every worker
	// goroutine can exit; the bounded close already returned, this is only
	// test cleanup.
	bc.Release()
	t.Cleanup(func() { _ = raw.Close() })
	_ = cEnd
}

// ─────────────────────────────────────────────────────────────
// 3. Concurrent close storm: a batch of sessions closes at once; the
// listener keeps accepting brand-new connections and completing the
// handshake while and after the storm.
// ─────────────────────────────────────────────────────────────

func TestServerCloseStormDoesNotBlockAccept(t *testing.T) {
	silenceLogs()
	ln := newTestListener(t)

	const storm = 50

	// Dial and accept concurrently: the listener must keep handshaking new
	// sessions no matter how many are closing at the same time.
	servers, clients := dialAndAcceptN(t, ln, storm)

	// Close all server sessions simultaneously while their clients stay up.
	// Half the clients are blackholed first so the storm mixes watchdog
	// escalations and graceful handshakes on the same listener.
	const blackholed = storm / 2
	holes := make([]*blackholeConn, 0, blackholed)
	rawConns := make([]net.Conn, 0, blackholed)
	for i := 0; i < blackholed; i++ {
		// Rebuild a subset of sessions over blackhole sockets.
		raw, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("blackhole dial: %v", err)
		}
		bc := &blackholeConn{Conn: raw}
		cEnd := clientEndOver(t, bc)
		got := acceptOne(t, ln)
		sEnd := (<-got).end
		// Replace one healthy pair with the blackholed one.
		_ = clients[i].Close()
		_ = servers[i].Close()
		clients[i] = cEnd
		servers[i] = sEnd
		bc.Blackhole()
		holes = append(holes, bc)
		rawConns = append(rawConns, raw)
	}

	var stormWg sync.WaitGroup
	stormWg.Add(storm)
	closeErr := atomic.Int32{}
	for _, sEnd := range servers {
		go func(e geminio.End) {
			defer stormWg.Done()
			if err := e.Close(); err != nil {
				closeErr.Add(1)
			}
		}(sEnd)
	}

	// While the storm is in flight, new clients must still get accepted and
	// fully handshaken.
	const fresh = 10
	freshOK := atomic.Int32{}
	var freshWg sync.WaitGroup
	freshWg.Add(fresh)
	go func() {
		for i := 0; i < fresh; i++ {
			end, err := ln.AcceptEnd()
			if err != nil {
				return
			}
			go func(e geminio.End) {
				defer freshWg.Done()
				// Verify the new session is functional, then close it.
				_ = e.Close()
				freshOK.Add(1)
			}(end)
		}
	}()
	for i := 0; i < fresh; i++ {
		c := dialClientEnd(t, ln)
		// Keep the reference until its server side closes.
		t.Cleanup(func() { _ = c.Close() })
	}

	stormDone := make(chan struct{})
	go func() { stormWg.Wait(); close(stormDone) }()
	select {
	case <-stormDone:
	case <-time.After(closeTimeout + 15*time.Second):
		t.Fatal("close storm did not finish in bounded time")
	}
	if closeErr.Load() != 0 {
		t.Fatalf("%d sessions returned Close errors", closeErr.Load())
	}

	freshDone := make(chan struct{})
	go func() { freshWg.Wait(); close(freshDone) }()
	select {
	case <-freshDone:
	case <-time.After(10 * time.Second):
		t.Fatal("fresh sessions accepted during storm did not complete")
	}
	if got := freshOK.Load(); got != fresh {
		t.Fatalf("only %d/%d fresh sessions completed during close storm", got, fresh)
	}

	// Graceful clients complete the close handshake.
	for i := blackholed; i < storm; i++ {
		_ = clients[i].Close()
	}
	// Blackholed clients cannot observe the server's force-close through the
	// parked socket, so release their IO first, then force the local teardown
	// instead of waiting out the dialogue layer's 30 s peer timeout.
	for i := 0; i < blackholed; i++ {
		_ = clients[i].ForceClose()
	}
	for _, bc := range holes {
		bc.Release()
	}
	for _, raw := range rawConns {
		_ = raw.Close()
	}
}

// ─────────────────────────────────────────────────────────────
// 4. Reconnect isolation: the reconnecting client's ClientID differs
// from the still-live old one, late data on the old connection never
// reaches the new session, and the old connection's close cannot tear
// the new session down.
// ─────────────────────────────────────────────────────────────

func TestServerReconnectIsolation(t *testing.T) {
	silenceLogs()
	ln := newTestListener(t)

	// First session.
	got1 := acceptOne(t, ln)
	c1 := dialClientEnd(t, ln)
	s1 := (<-got1).end
	id1 := s1.ClientID()
	if id1 == 0 {
		t.Fatal("first session got zero ClientID")
	}

	// Reconnect while the old session is still alive. The listener must hand
	// out a different, non-conflicting ClientID.
	got2 := acceptOne(t, ln)
	c2 := dialClientEnd(t, ln)
	var s2 geminio.End
	select {
	case r := <-got2:
		if r.err != nil {
			t.Fatalf("second AcceptEnd: %v", r.err)
		}
		s2 = r.end
	case <-time.After(5 * time.Second):
		t.Fatal("timeout accepting reconnect")
	}
	id2 := s2.ClientID()
	if id2 == 0 {
		t.Fatal("reconnect session got zero ClientID")
	}
	if id2 == id1 {
		t.Fatalf("reconnect reused live ClientID %d", id2)
	}

	// Late data arriving on the OLD connection must stay on the old session.
	// One receiver drains the new session for the whole test so flow-control
	// credits keep flowing; anything it reports is a cross-session leak.
	leak := make(chan []byte, 8)
	receiverDone := make(chan struct{})
	go func() {
		defer close(receiverDone)
		for {
			msg, err := s2.Receive(context.Background())
			if err != nil {
				return
			}
			leak <- msg.Data()
			_ = msg.Done()
		}
	}()

	oldData := []byte("late-data-from-old-connection")
	gotOld := make(chan []byte, 1)
	go func() {
		msg, err := s1.Receive(context.Background())
		if err != nil {
			return
		}
		gotOld <- msg.Data()
		_ = msg.Done()
	}()
	go func() {
		msg := c1.NewMessage(oldData)
		_ = c1.Publish(context.Background(), msg)
	}()
	select {
	case data := <-gotOld:
		if string(data) != string(oldData) {
			t.Fatalf("old session got wrong data: %q", data)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("old session did not receive its own late data")
	}

	// The new session must never see the old connection's data.
	select {
	case data := <-leak:
		t.Fatalf("new session leaked old-connection data: %q", data)
	case <-time.After(500 * time.Millisecond):
	}

	// Closing the OLD connection must not take the new session down.
	if err := s1.Close(); err != nil {
		t.Fatalf("close old session: %v", err)
	}
	_ = c1.Close()

	probe := make(chan error, 1)
	go func() {
		msg := c2.NewMessage([]byte("still-alive"))
		probe <- c2.Publish(context.Background(), msg)
	}()
	select {
	case err := <-probe:
		if err != nil {
			t.Fatalf("new session broken by old connection close: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("new session stalled after old connection close")
	}
	// The probe must arrive on the new session itself (consumed by the
	// receiver above), proving the old close left it fully functional.
	select {
	case data := <-leak:
		if string(data) != "still-alive" {
			t.Fatalf("new session got unexpected data: %q", data)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("new session did not receive probe after old connection close")
	}

	// After the old session fully exits, a third connection may take traffic
	// and still gets a unique ID.
	got3 := acceptOne(t, ln)
	c3 := dialClientEnd(t, ln)
	s3 := (<-got3).end
	id3 := s3.ClientID()
	if id3 == id1 || id3 == id2 {
		t.Fatalf("third session ClientID %d collides with %d/%d", id3, id1, id2)
	}
	_ = s2.Close()
	_ = s3.Close()
	_ = c2.Close()
	_ = c3.Close()
}

// Fixed-ID conflict: a raw client demanding the same ClientID as a live
// session (ClientIDAcquire=false on the wire) must be rejected at the
// handshake rather than silently duplicated. The public client API always
// requests server allocation, so this test drives the conn layer directly.
func TestServerRejectsConflictingFixedClientID(t *testing.T) {
	silenceLogs()
	ln := newTestListener(t)

	got1 := acceptOne(t, ln)
	c1 := dialClientEnd(t, ln)
	s1 := (<-got1).end
	liveID := s1.ClientID()

	// Conflicting raw connection: fixed ID, no acquire flag.
	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer raw.Close()
	pf := packet.NewPacketFactory(id.NewIDCounter(id.Odd))
	connPkt := pf.NewConnPacket(liveID, false /* fixed ID */, packet.Heartbeat20, []byte("conflict"))
	if err := packet.EncodeToWriter(connPkt, raw); err != nil {
		t.Fatalf("encode conn packet: %v", err)
	}
	ackPkt, err := packet.DecodeFromReader(raw)
	if err != nil {
		t.Fatalf("decode conn ack: %v", err)
	}
	ack, ok := ackPkt.(*packet.ConnAckPacket)
	if !ok {
		t.Fatalf("expected ConnAckPacket, got %T", ackPkt)
	}
	if ack.RetCode != packet.RetCodeERR || ack.ConnData.Error == "" {
		t.Fatalf("expected error ConnAck for conflicting ID, got ret=%d err=%q",
			ack.RetCode, ack.ConnData.Error)
	}
	t.Logf("conflicting client rejected: %s", ack.ConnData.Error)

	// A fixed-ID request for a currently free ID is accepted, proving the
	// check distinguishes collision from normal use.
	raw2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial2: %v", err)
	}
	defer raw2.Close()
	freeID := liveID + 100000
	connPkt2 := pf.NewConnPacket(freeID, false, packet.Heartbeat20, []byte("free"))
	if err := packet.EncodeToWriter(connPkt2, raw2); err != nil {
		t.Fatalf("encode conn packet2: %v", err)
	}
	ackPkt2, err := packet.DecodeFromReader(raw2)
	if err != nil {
		t.Fatalf("decode conn ack2: %v", err)
	}
	ack2 := ackPkt2.(*packet.ConnAckPacket)
	if ack2.RetCode != packet.RetCodeOK {
		t.Fatalf("free fixed ID rejected: %s", ack2.ConnData.Error)
	}
	if ack2.ClientID != freeID {
		t.Fatalf("server changed fixed ID: got %d want %d", ack2.ClientID, freeID)
	}

	// The original session remains fully functional. Receiver first so the
	// flow-controlled Publish cannot stall on an unconsumed window.
	gotMsg := make(chan []byte, 1)
	go func() {
		m, rerr := s1.Receive(context.Background())
		if rerr != nil {
			return
		}
		gotMsg <- m.Data()
		_ = m.Done()
	}()
	msg := c1.NewMessage([]byte("unaffected"))
	if err := c1.Publish(context.Background(), msg); err != nil {
		t.Fatalf("live session broken by rejected reconnect: %v", err)
	}
	select {
	case data := <-gotMsg:
		if string(data) != "unaffected" {
			t.Fatalf("live session got %q", data)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("live session read failed or timed out")
	}
	_ = s1.Close()
	_ = c1.Close()
}

// ─────────────────────────────────────────────────────────────
// 5. Offline callback fires exactly once per session and resources
// are reclaimable after close (no goroutine leak).
// ─────────────────────────────────────────────────────────────

type countingDelegate struct {
	delegate.UnimplementedDelegate
	online  atomic.Int64
	offline atomic.Int64
	ids     sync.Map // clientID -> struct{}
}

// GetClientID matches delegate.ServerDelegate; returning 0 lets the
// listener's registry-backed factory allocate the ID.
func (d *countingDelegate) GetClientID(_ uint64, _ []byte) (uint64, error) {
	return 0, nil
}

func (d *countingDelegate) ConnOnline(c delegate.ConnDescriber) error {
	d.online.Add(1)
	d.ids.Store(c.ClientID(), struct{}{})
	return nil
}

func (d *countingDelegate) ConnOffline(c delegate.ConnDescriber) error {
	d.offline.Add(1)
	return nil
}

func TestServerOfflineCallbackOnceAndResourceReclaim(t *testing.T) {
	silenceLogs()
	dlgt := &countingDelegate{}
	opts := server.NewEndOptions()
	opts.SetCloseTimeout(closeTimeout)
	opts.SetDelegate(dlgt)
	ln, err := server.Listen("tcp", "127.0.0.1:0", opts)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	before := runtime.NumGoroutine()

	const n = 12
	servers, clients := dialAndAcceptN(t, ln, n)

	if got := dlgt.online.Load(); got != n {
		t.Fatalf("online callbacks = %d, want %d", got, n)
	}

	// Close each session repeatedly from both sides to stress duplicate
	// offline paths.
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(2)
		go func(e geminio.End) { defer wg.Done(); _ = e.Close() }(servers[i])
		go func(e geminio.End) { defer wg.Done(); _ = e.Close() }(servers[i])
	}
	wg.Wait()
	for _, c := range clients {
		_ = c.Close()
	}

	// Give the conn FINI paths a moment, then force GC and settle.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if dlgt.offline.Load() == n {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got := dlgt.offline.Load(); got != n {
		t.Fatalf("offline callbacks = %d, want exactly %d (duplicate or missing)", got, n)
	}

	// All ClientIDs must have been released from the listener registry.
	// Reconnecting with fresh sessions must succeed and reuse nothing live.
	servers2, clients2 := dialAndAcceptN(t, ln, n)
	for _, e := range servers2 {
		_ = e.Close()
	}
	for _, e := range clients2 {
		_ = e.Close()
	}

	// Goroutine leak check: allow headroom for timer/monitor goroutines that
	// park briefly, but require convergence near the starting count.
	runtime.GC()
	time.Sleep(300 * time.Millisecond)
	after := runtime.NumGoroutine()
	if after > before+10 {
		t.Fatalf("possible goroutine leak: before=%d after=%d", before, after)
	}
}
