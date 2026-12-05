package hyperliquid

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// reconnectTestServer is a controllable local websocket server used to exercise
// disconnect/reconnect timing without any real network. Every text frame the
// client sends is forwarded on frames; "post" frames are answered when
// answerPosts is enabled.
type reconnectTestServer struct {
	t           *testing.T
	url         string
	frames      chan []byte
	connections atomic.Int32
	answerPosts atomic.Bool

	mu         sync.Mutex
	conns      map[*websocket.Conn]struct{} // currently accepted, open connections
	methods    map[string]int               // total frames seen, keyed by method
	upgrader   websocket.Upgrader
	httpSrv    *httptest.Server
	dropFirst  chan struct{} // closed by the test to break the first connection
	acceptGate atomic.Bool   // when true, new connections wait on gateCh
	gateCh     chan struct{} // released by the test to let blocked connections through
}

func newReconnectTestServer(t *testing.T, answerPosts bool) *reconnectTestServer {
	t.Helper()

	s := &reconnectTestServer{
		t:         t,
		frames:    make(chan []byte, 256),
		conns:     make(map[*websocket.Conn]struct{}),
		methods:   make(map[string]int),
		dropFirst: make(chan struct{}),
		gateCh:    make(chan struct{}),
		upgrader: websocket.Upgrader{
			CheckOrigin: func(*http.Request) bool { return true },
		},
	}
	s.answerPosts.Store(answerPosts)
	srvDone := make(chan struct{})

	s.httpSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// When the gate is armed, block the upgrade (and thus the client's
		// dial) until the test releases it or the server shuts down.
		if s.acceptGate.Load() {
			select {
			case <-s.gateCh:
			case <-srvDone:
				return
			}
		}
		conn, err := s.upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		n := s.connections.Add(1)
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()

		if n == 1 {
			// Drain frames on a side goroutine until the test breaks this
			// connection, so frames sent before the drop stay observable.
			go func() {
				for {
					_, frame, err := conn.ReadMessage()
					if err != nil {
						return
					}
					s.recordFrame(frame)
				}
			}()
			<-s.dropFirst
			// Closing the websocket conn unblocks the peer's blocked read,
			// including on Windows; the handler return then frees the request.
			_ = conn.Close()
			s.mu.Lock()
			delete(s.conns, conn)
			s.mu.Unlock()
			return
		}

		defer func() {
			s.mu.Lock()
			delete(s.conns, conn)
			s.mu.Unlock()
			_ = conn.Close()
		}()
		for {
			_, frame, err := conn.ReadMessage()
			if err != nil {
				return
			}
			s.recordFrame(frame)
			if s.answerPosts.Load() {
				var cmd testWsPostFrame
				if json.Unmarshal(frame, &cmd) == nil && cmd.Method == "post" {
					if err := writeTestWsPostResponse(
						conn, cmd.ID, cmd.Request.Type, cmd.Request.Payload,
					); err != nil {
						return
					}
				}
			}
		}
	}))
	t.Cleanup(func() {
		close(srvDone)
		s.httpSrv.Close()
	})
	s.url = s.httpSrv.URL
	return s
}

// recordFrame both forwards the frame to the test channel and tallies its
// method, so assertions can count frames that other helpers already consumed.
func (s *reconnectTestServer) recordFrame(frame []byte) {
	var got map[string]any
	if json.Unmarshal(frame, &got) == nil {
		if method, ok := got["method"].(string); ok {
			s.mu.Lock()
			s.methods[method]++
			s.mu.Unlock()
		}
	}
	s.frames <- frame
}

func (s *reconnectTestServer) methodCount(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.methods[method]
}

// dropFirstConnection breaks the first TCP connection without a close frame.
func (s *reconnectTestServer) dropFirstConnection() {
	close(s.dropFirst)
}

// armGate makes every subsequent connection wait until releaseGate is called,
// producing a deterministic window in which the client has no connection.
func (s *reconnectTestServer) armGate() {
	s.acceptGate.Store(true)
}

func (s *reconnectTestServer) releaseGate() {
	if s.acceptGate.Swap(false) {
		close(s.gateCh)
	}
}

// dropLatestConnection breaks whatever connection is currently accepted.
func (s *reconnectTestServer) dropLatestConnection() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for conn := range s.conns {
		_ = conn.Close()
	}
}

// writeLatest sends a server-to-client frame on the currently open connection.
func (s *reconnectTestServer) writeLatest(t *testing.T, msg []byte) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.NotEmpty(t, s.conns, "no open server connection to write on")
	for conn := range s.conns {
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, msg))
	}
}

func (s *reconnectTestServer) waitConnections(t *testing.T, want int32) {
	t.Helper()
	require.Eventually(t, func() bool {
		return s.connections.Load() >= want
	}, 5*time.Second, 10*time.Millisecond,
		"expected at least %d connections, got %d", want, s.connections.Load())
}

// nextFrame waits for a frame and unmarshals it generically.
func (s *reconnectTestServer) nextFrame(t *testing.T) map[string]any {
	t.Helper()
	select {
	case f := <-s.frames:
		var got map[string]any
		require.NoError(t, json.Unmarshal(f, &got))
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("no frame received")
		return nil
	}
}

// requireFrame waits for a frame whose "method" equals method and returns it.
func (s *reconnectTestServer) requireFrame(t *testing.T, method string) map[string]any {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case f := <-s.frames:
			var got map[string]any
			require.NoError(t, json.Unmarshal(f, &got))
			if got["method"] == method {
				return got
			}
		case <-deadline:
			t.Fatalf("no %q frame received", method)
		}
	}
}

// requireNoFrame asserts that no frame matching method arrives within wait.
func (s *reconnectTestServer) requireNoFrame(t *testing.T, method string, wait time.Duration) {
	t.Helper()
	deadline := time.After(wait)
	for {
		select {
		case f := <-s.frames:
			var got map[string]any
			require.NoError(t, json.Unmarshal(f, &got))
			if got["method"] == method {
				t.Fatalf("unexpected %q frame: %s", method, string(f))
			}
		case <-deadline:
			return
		}
	}
}

func newReconnectClient(t *testing.T, url string) *WebsocketClient {
	t.Helper()
	return newReconnectClientWithWait(t, url, 10*time.Millisecond)
}

func newReconnectClientWithWait(t *testing.T, url string, wait time.Duration) *WebsocketClient {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	client, err := NewWebsocketClient(url)
	require.NoError(t, err)
	client.reconnectWait = wait
	require.NoError(t, client.Connect(ctx))
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// TestReconnectResubscribesLiveSubscriptions checks that subscriptions alive
// when the connection breaks are replayed on the new connection, with the same
// frame format, and that every observer of the shared key keeps receiving
// messages.
func TestReconnectResubscribesLiveSubscriptions(t *testing.T) {
	srv := newReconnectTestServer(t, false)
	client := newReconnectClient(t, srv.url)

	msgs1 := make(chan AllMids, 4)
	msgs2 := make(chan AllMids, 4)

	sub1, err := client.AllMids(AllMidsSubscriptionParams{}, func(msg AllMids, err error) {
		if err == nil {
			msgs1 <- msg
		}
	})
	require.NoError(t, err)
	sub2, err := client.AllMids(AllMidsSubscriptionParams{}, func(msg AllMids, err error) {
		if err == nil {
			msgs2 <- msg
		}
	})
	require.NoError(t, err)

	// One server-side subscription for both observers.
	frame := srv.requireFrame(t, "subscribe")
	require.Equal(t, ChannelAllMids, frame["subscription"].(map[string]any)["type"])
	srv.requireNoFrame(t, "subscribe", 100*time.Millisecond)

	srv.dropFirstConnection()
	srv.waitConnections(t, 2)

	// The live subscription must be replayed exactly once on the new
	// connection, using the unchanged subscribe frame format.
	replay := srv.requireFrame(t, "subscribe")
	require.JSONEq(t, `{"method":"subscribe","subscription":{"type":"allMids"}}`,
		string(mustMarshalJSON(t, replay)))
	srv.requireNoFrame(t, "subscribe", 100*time.Millisecond)
	srv.requireNoFrame(t, "unsubscribe", 100*time.Millisecond)

	// Deliver a message on the new connection and expect both observers to get it.
	srv.writeLatest(t, []byte(`{"channel":"allMids","data":{"mids":{"BTC":"42000"}}}`))

	want := AllMids{Mids: map[string]string{"BTC": "42000"}}
	require.Equal(t, want, requireTestWsMessage(t, msgs1))
	require.Equal(t, want, requireTestWsMessage(t, msgs2))

	sub1.Close()
	sub2.Close()
	srv.requireFrame(t, "unsubscribe")
}

// TestReconnectSharedSubscriptionRefcount covers the shared subscription
// refcount: leaving while other observers stay sends nothing, the closed
// observer stops receiving messages, and the server-side cancel only happens
// when the last observer leaves.
func TestReconnectSharedSubscriptionRefcount(t *testing.T) {
	srv := newReconnectTestServer(t, false)
	client := newReconnectClient(t, srv.url)

	msgs1 := make(chan AllMids, 4)
	msgs2 := make(chan AllMids, 4)

	sub1, err := client.AllMids(AllMidsSubscriptionParams{}, func(msg AllMids, err error) {
		if err == nil {
			msgs1 <- msg
		}
	})
	require.NoError(t, err)
	sub2, err := client.AllMids(AllMidsSubscriptionParams{}, func(msg AllMids, err error) {
		if err == nil {
			msgs2 <- msg
		}
	})
	require.NoError(t, err)
	_ = srv.requireFrame(t, "subscribe")

	// First observer leaves: the shared server subscription must stay alive.
	sub1.Close()
	srv.requireNoFrame(t, "unsubscribe", 200*time.Millisecond)

	// The remaining observer still receives messages, the closed one does not.
	srv.writeLatest(t, []byte(`{"channel":"allMids","data":{"mids":{"ETH":"3000"}}}`))
	require.Equal(t, AllMids{Mids: map[string]string{"ETH": "3000"}},
		requireTestWsMessage(t, msgs2))
	select {
	case msg := <-msgs1:
		t.Fatalf("closed observer must not receive messages, got %v", msg)
	default:
	}

	// Last observer leaves: the cancel frame is sent now.
	sub2.Close()
	srv.requireFrame(t, "unsubscribe")
	srv.requireNoFrame(t, "unsubscribe", 100*time.Millisecond)
}

// TestReconnectReplaysEveryLiveKey verifies that two different subscriptions
// are both replayed once on the new connection, in addition to their single
// initial subscribe frames.
func TestReconnectReplaysEveryLiveKey(t *testing.T) {
	srv := newReconnectTestServer(t, false)
	client := newReconnectClient(t, srv.url)

	gotBbo := make(chan Bbo, 2)
	gotMids := make(chan AllMids, 2)

	_, err := client.Bbo(BboSubscriptionParams{Coin: "BTC"}, func(msg Bbo, err error) {
		if err == nil {
			gotBbo <- msg
		}
	})
	require.NoError(t, err)
	_, err = client.AllMids(AllMidsSubscriptionParams{}, func(msg AllMids, err error) {
		if err == nil {
			gotMids <- msg
		}
	})
	require.NoError(t, err)

	first := map[string]int{}
	for range 2 {
		f := srv.nextFrame(t)
		first[f["method"].(string)+":"+f["subscription"].(map[string]any)["type"].(string)]++
	}
	require.Equal(t, map[string]int{"subscribe:bbo": 1, "subscribe:allMids": 1}, first)

	srv.dropFirstConnection()
	srv.waitConnections(t, 2)

	replayed := map[string]int{}
	deadline := time.After(5 * time.Second)
	for len(replayed) < 2 {
		select {
		case f := <-srv.frames:
			var got map[string]any
			require.NoError(t, json.Unmarshal(f, &got))
			replayed[got["subscription"].(map[string]any)["type"].(string)]++
		case <-deadline:
			t.Fatalf("missing replays, got %v", replayed)
		}
	}
	require.Equal(t, map[string]int{"bbo": 1, "allMids": 1}, replayed)
	srv.requireNoFrame(t, "unsubscribe", 150*time.Millisecond)
}

// TestReconnectDoesNotReplayUnsubscribedKey verifies that a subscription whose
// last observer left during the outage is not replayed on the new connection
// and produces no unsubscribe frame (there is nothing to cancel server-side).
func TestReconnectDoesNotReplayUnsubscribedKey(t *testing.T) {
	srv := newReconnectTestServer(t, false)
	client := newReconnectClientWithWait(t, srv.url, 10*time.Millisecond)

	msgs := make(chan AllMids, 4)
	sub, err := client.AllMids(AllMidsSubscriptionParams{}, func(msg AllMids, err error) {
		if err == nil {
			msgs <- msg
		}
	})
	require.NoError(t, err)
	_ = srv.requireFrame(t, "subscribe")

	// Block the reconnect dial, then drop the live connection: there is now a
	// deterministic window with no connection at all.
	srv.armGate()
	srv.dropFirstConnection()
	require.Eventually(t, func() bool {
		client.connMu.RLock()
		defer client.connMu.RUnlock()
		return client.conn == nil
	}, 2*time.Second, 5*time.Millisecond, "client did not notice the dropped connection")

	// Unsubscribe while there is no connection: the frame cannot be sent and
	// must not be retried later, nor the key replayed.
	sub.Close()

	// Allow the reconnect through; the dropped key must neither be replayed
	// nor produce an unsubscribe frame.
	srv.releaseGate()
	srv.waitConnections(t, 2)
	srv.requireNoFrame(t, "subscribe", 400*time.Millisecond)
	srv.requireNoFrame(t, "unsubscribe", 400*time.Millisecond)
}

// TestReconnectPendingPostFailsFast verifies that a request whose frame reached
// a connection which then breaks fails with a connection interruption error as
// soon as the drop is detected, instead of hanging until the caller times out.
func TestReconnectPendingPostFailsFast(t *testing.T) {
	srv := newReconnectTestServer(t, false) // posts are never answered
	client := newReconnectClient(t, srv.url)

	postErr := make(chan error, 1)
	go func() {
		_, err := client.Post(context.Background(), "info",
			map[string]string{"type": "allMids"})
		postErr <- err
	}()

	_ = srv.requireFrame(t, "post")
	srv.dropFirstConnection()

	select {
	case err := <-postErr:
		require.Error(t, err)
		require.ErrorIs(t, err, ErrWebsocketDisconnected)
	case <-time.After(5 * time.Second):
		t.Fatal("pending post was not failed when the connection broke")
	}
}

// TestReconnectPostDuringOutageCompletes verifies that a request issued while
// the connection is down (its frame cannot be written yet) waits for recovery,
// then completes normally on the new connection; it never hangs and keeps the
// unchanged post frame format.
func TestReconnectPostDuringOutageCompletes(t *testing.T) {
	srv := newReconnectTestServer(t, true) // post frames are answered
	client := newReconnectClient(t, srv.url)

	// Hold the reconnect dial, then break the live connection: the client is
	// now deterministically offline and cannot complete a dial.
	srv.armGate()
	srv.dropFirstConnection()
	require.Eventually(t, func() bool {
		client.connMu.RLock()
		defer client.connMu.RUnlock()
		return client.conn == nil
	}, 2*time.Second, 5*time.Millisecond, "client did not notice the dropped connection")

	type result struct {
		raw json.RawMessage
		err error
	}
	resCh := make(chan result, 1)
	go func() {
		raw, err := client.Post(context.Background(), "info",
			map[string]string{"type": "allMids"})
		resCh <- result{raw, err}
	}()

	// While the gate is closed no post frame can reach any connection.
	srv.requireNoFrame(t, "post", 200*time.Millisecond)

	// Recover the connection: the waiting request is retried and answered.
	srv.releaseGate()
	srv.waitConnections(t, 2)
	postFrame := srv.requireFrame(t, "post")
	require.Equal(t, "post", postFrame["method"])
	require.Equal(t, "info", postFrame["request"].(map[string]any)["type"])

	select {
	case res := <-resCh:
		require.NoError(t, res.err)
		require.JSONEq(t, `{"type":"allMids"}`, string(res.raw))
	case <-time.After(5 * time.Second):
		t.Fatal("post issued during the outage did not complete after reconnect")
	}
}

// TestReconnectPostDuringOutageContextCancel verifies that a request waiting
// for the connection to come back ends explicitly when its context is
// canceled, instead of hanging.
func TestReconnectPostDuringOutageContextCancel(t *testing.T) {
	srv := newReconnectTestServer(t, true)
	client := newReconnectClient(t, srv.url)

	srv.armGate()
	srv.dropFirstConnection()
	require.Eventually(t, func() bool {
		client.connMu.RLock()
		defer client.connMu.RUnlock()
		return client.conn == nil
	}, 2*time.Second, 5*time.Millisecond, "client did not notice the dropped connection")

	ctx, cancel := context.WithCancel(context.Background())
	postErr := make(chan error, 1)
	go func() {
		_, err := client.Post(ctx, "info", map[string]string{"type": "allMids"})
		postErr <- err
	}()
	srv.requireNoFrame(t, "post", 200*time.Millisecond)

	cancel()
	select {
	case err := <-postErr:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("waiting post did not return when its context was canceled")
	}
	srv.releaseGate()
}

// TestCloseDuringOutageFailsWaitingPost verifies that closing the client while
// a reconnect is pending fails the in-flight request with the interruption
// error, fails a request waiting for recovery with ErrWebsocketClosed,
// prevents further reconnects and stops all writes.
func TestCloseDuringOutageFailsWaitingPost(t *testing.T) {
	srv := newReconnectTestServer(t, true)
	// A long backoff guarantees the first reconnect attempt happens only after
	// the test has armed the gate and closed the client, removing dial races.
	client := newReconnectClientWithWait(t, srv.url, 5*time.Second)

	// A request in flight when the drop happens fails with the interruption.
	inFlightErr := make(chan error, 1)
	go func() {
		_, err := client.Post(context.Background(), "info",
			map[string]string{"type": "allMids"})
		inFlightErr <- err
	}()
	_ = srv.requireFrame(t, "post")

	// Hold any reconnect dial at the gate, so after the drop the client is
	// deterministically in the "no connection, trying to reconnect" state.
	srv.armGate()
	srv.dropFirstConnection()
	select {
	case err := <-inFlightErr:
		require.ErrorIs(t, err, ErrWebsocketDisconnected)
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight post was not failed on disconnect")
	}

	// A new request during the outage waits for recovery...
	waitingErr := make(chan error, 1)
	go func() {
		_, err := client.Post(context.Background(), "info",
			map[string]string{"type": "allMids"})
		waitingErr <- err
	}()

	// ...until Close fails it explicitly and stops the reconnect loop.
	require.NoError(t, client.Close())

	select {
	case err := <-waitingErr:
		require.ErrorIs(t, err, ErrWebsocketClosed)
	case <-time.After(5 * time.Second):
		t.Fatal("waiting post was not failed on Close")
	}

	// Releasing the gate must not produce a new connection: a closed client
	// never reconnects and never writes. The gate stays armed, so any stray
	// reconnect dial cannot even complete the upgrade.
	time.Sleep(300 * time.Millisecond)
	require.Equal(t, int32(1), srv.connections.Load(),
		"client must not reconnect after Close")
	srv.requireNoFrame(t, "post", 300*time.Millisecond)

	// Everything issued after Close fails immediately, without a write.
	_, err := client.Post(context.Background(), "info", map[string]string{"type": "x"})
	require.ErrorIs(t, err, ErrWebsocketClosed)
}

// TestCloseFailsPendingPostOnHealthyConnection verifies that closing a healthy
// client still fails any request awaiting an answer with ErrWebsocketClosed.
func TestCloseFailsPendingPostOnHealthyConnection(t *testing.T) {
	srv := newReconnectTestServer(t, false)
	client := newReconnectClient(t, srv.url)

	postErr := make(chan error, 1)
	go func() {
		_, err := client.Post(context.Background(), "info",
			map[string]string{"type": "allMids"})
		postErr <- err
	}()
	_ = srv.requireFrame(t, "post")

	require.NoError(t, client.Close())
	select {
	case err := <-postErr:
		require.ErrorIs(t, err, ErrWebsocketClosed)
	case <-time.After(5 * time.Second):
		t.Fatal("pending post was not failed by Close")
	}
}

// TestReconnectNoDuplicateFramesOrPingLoops drives two outage cycles and
// asserts each live subscription is replayed exactly once per connection with
// no unsubscribe frames, and that only one ping loop survives all reconnects.
func TestReconnectNoDuplicateFramesOrPingLoops(t *testing.T) {
	srv := newReconnectTestServer(t, false)
	client := newReconnectClient(t, srv.url)

	msgs := make(chan AllMids, 8)
	_, err := client.AllMids(AllMidsSubscriptionParams{}, func(msg AllMids, err error) {
		if err == nil {
			msgs <- msg
		}
	})
	require.NoError(t, err)
	_ = srv.requireFrame(t, "subscribe")

	// First outage: the server drops connection 1 on demand.
	srv.dropFirstConnection()
	srv.waitConnections(t, 2)
	_ = srv.requireFrame(t, "subscribe")

	// Second outage: drop whatever connection is currently up.
	srv.dropLatestConnection()
	srv.waitConnections(t, 3)
	_ = srv.requireFrame(t, "subscribe")

	// Exactly three subscribe frames in total (one per connection), no
	// duplicates, no unsubscribe frames. require.Eventually tolerates the
	// scheduling delay of the last replay.
	require.Eventually(t, func() bool { return srv.methodCount("subscribe") == 3 },
		3*time.Second, 10*time.Millisecond,
		"want one subscribe frame per connection (3), got %d",
		srv.methodCount("subscribe"))
	require.Equal(t, 0, srv.methodCount("unsubscribe"))

	require.Eventually(t, func() bool { return countPingPumps() == 1 },
		time.Second, 10*time.Millisecond,
		"expected a single ping loop after repeated reconnects, got %d",
		countPingPumps())
}

func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	bts, err := json.Marshal(v)
	require.NoError(t, err)
	return bts
}
