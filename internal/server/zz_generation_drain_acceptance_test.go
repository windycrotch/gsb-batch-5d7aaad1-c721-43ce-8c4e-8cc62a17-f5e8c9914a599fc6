package server

// Local acceptance/verification tests for the two formal behaviors introduced
// by this change:
//
//   - session generations: re-registering a released subdomain creates a fresh
//     generation; the old identity is rejected on data sockets and old queued
//     connections are invalidated and can never be consumed by the new session;
//   - shutdown draining: waiting visitors receive an immediate 503, queued
//     sockets are closed, in-flight forwards are bounded and force-closed,
//     Start returns inside the 5s budget and post-shutdown ports refuse new
//     connections.
//
// These tests drive the real TCP control/public listeners (and, for the
// white-box race/eviction cases, net.Pipe plus handleControlConnection), so
// they exercise the production entry protocol rather than same-package
// doubles only.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kernelshard/expose/internal/server/protocol"
)

const zzgdDomain = "localhost"

type zzgdHTTPResult struct {
	status int
	body   string
	err    error
}

func zzgdDial(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial %q: %v", addr, err)
	}
	return c
}

// zzgdRegister performs a real control-plane registration over TCP and returns
// the open client-side control connection together with the response.
func zzgdRegister(t *testing.T, controlAddr, sub string) (net.Conn, protocol.TunnelResponse) {
	t.Helper()
	c := zzgdDial(t, controlAddr)
	if err := json.NewEncoder(c).Encode(protocol.TunnelRequest{
		Type:      protocol.TypeControl,
		Subdomain: sub,
	}); err != nil {
		_ = c.Close()
		t.Fatalf("encode registration: %v", err)
	}
	var resp protocol.TunnelResponse
	if err := json.NewDecoder(c).Decode(&resp); err != nil {
		_ = c.Close()
		t.Fatalf("decode registration response: %v", err)
	}
	if resp.Error != "" {
		_ = c.Close()
		t.Fatalf("registration of %q failed: %s", sub, resp.Error)
	}
	if resp.Subdomain != sub {
		_ = c.Close()
		t.Fatalf("assigned subdomain = %q, want %q", resp.Subdomain, sub)
	}
	if resp.SessionSecret == "" {
		_ = c.Close()
		t.Fatal("registration response missing server-issued session secret")
	}
	return c, resp
}

// zzgdDataHandshake opens a TypeData socket carrying the generation token.
func zzgdDataHandshake(t *testing.T, controlAddr, sub, secret string) net.Conn {
	t.Helper()
	c := zzgdDial(t, controlAddr)
	req := protocol.TunnelRequest{
		Type:          protocol.TypeData,
		Subdomain:     sub,
		SessionSecret: secret,
		SessionID:     secret,
	}
	if err := json.NewEncoder(c).Encode(req); err != nil {
		_ = c.Close()
		t.Fatalf("encode data handshake: %v", err)
	}
	return c
}

func zzgdWaitUntil(t *testing.T, timeout time.Duration, msg string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", msg)
}

func zzgdLoad(t *testing.T, srv *Server, sub string) ClientConnection {
	t.Helper()
	v, ok := srv.tunnels.Load(sub)
	if !ok {
		t.Fatalf("tunnel %q not present in tunnels map", sub)
	}
	return v.(ClientConnection)
}

// zzgdQueueLen returns the queued-data-connection count, or -1 when the
// subdomain is not registered.
func zzgdQueueLen(srv *Server, sub string) int {
	v, ok := srv.tunnels.Load(sub)
	if !ok {
		return -1
	}
	return len(v.(ClientConnection).dataConns)
}

// zzgdAssertReadClosed expects the peer end to have been closed by the server.
func zzgdAssertReadClosed(t *testing.T, c net.Conn, timeout time.Duration) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, 16)
	if _, err := c.Read(buf); err == nil {
		t.Fatalf("expected %p to be closed, but a read succeeded", c)
	}
}

// zzgdMockLaptop acts as the tunnel client: reads the forwarded request and
// answers with a fixed body, then closes its side (Connection: close).
func zzgdMockLaptop(t *testing.T, c net.Conn, body string) {
	t.Helper()
	go func() {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 8192)
		n, err := c.Read(buf)
		if err != nil || n == 0 {
			return
		}
		resp := fmt.Sprintf(
			"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
			len(body), body,
		)
		_, _ = c.Write([]byte(resp))
		_ = c.Close()
	}()
}

func zzgdDoRequestAsync(baseURL, host string) <-chan zzgdHTTPResult {
	ch := make(chan zzgdHTTPResult, 1)
	go func() {
		client := &http.Client{
			Timeout:   8 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		}
		req, _ := http.NewRequest(http.MethodGet, baseURL+"/zz-acceptance", nil)
		req.Host = host
		resp, err := client.Do(req)
		if err != nil {
			ch <- zzgdHTTPResult{err: err}
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		ch <- zzgdHTTPResult{status: resp.StatusCode, body: string(b)}
	}()
	return ch
}

func zzgdStartReal(t *testing.T, drain time.Duration) (*Server, context.CancelFunc, <-chan error) {
	t.Helper()
	srv := NewServer(zzgdDomain, 0, 0)
	if drain > 0 {
		srv.SetShutdownTimeout(drain)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start(ctx) }()
	select {
	case <-srv.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("server failed to signal ready")
	}
	t.Cleanup(cancel)
	return srv, cancel, errCh
}

func zzgdHTTPBase(srv *Server) string {
	return "http://" + srv.PublicAddr()
}

// A1: re-registering a released subdomain is a fresh session; the old session
// identity is rejected and the new session's visitor request is served by the
// new generation's data connection.
func TestZZGenDrain_A1_ReregisterFreshGeneration(t *testing.T) {
	srv, cancel, errCh := zzgdStartReal(t, 200*time.Millisecond)
	defer cancel()

	ctrlAddr := srv.ControlAddr()
	base := zzgdHTTPBase(srv)
	const sub = "zzgda1"
	host := sub + "." + zzgdDomain

	ctrl1, resp1 := zzgdRegister(t, ctrlAddr, sub)
	secret1 := resp1.SessionSecret

	// A data socket from the old generation is parked before release.
	oldData := zzgdDataHandshake(t, ctrlAddr, sub, secret1)
	zzgdWaitUntil(t, 2*time.Second, "old generation data queued",
		func() bool { return zzgdQueueLen(srv, sub) == 1 })

	// Release the old control connection.
	if err := ctrl1.Close(); err != nil {
		t.Fatal(err)
	}
	zzgdWaitUntil(t, 2*time.Second, "old registration evicted",
		func() bool { return zzgdQueueLen(srv, sub) == -1 })
	// The old queued data connection must be invalidated (closed).
	zzgdAssertReadClosed(t, oldData, 2*time.Second)

	// Re-register the same subdomain -> brand-new generation identity.
	ctrl2, resp2 := zzgdRegister(t, ctrlAddr, sub)
	defer ctrl2.Close()
	secret2 := resp2.SessionSecret
	if secret2 == "" || secret2 == secret1 {
		t.Fatalf("expected a fresh session secret after re-registration, got %q (old %q)", secret2, secret1)
	}
	if resp2.SessionID != secret2 {
		t.Fatalf("SessionID=%q must equal issued SessionSecret=%q", resp2.SessionID, secret2)
	}

	// A data socket presenting the OLD identity must be rejected and not queued.
	stale, err := net.DialTimeout("tcp", ctrlAddr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial control for stale data: %v", err)
	}
	defer stale.Close()
	if err := json.NewEncoder(stale).Encode(protocol.TunnelRequest{
		Type:          protocol.TypeData,
		Subdomain:     sub,
		SessionSecret: secret1,
	}); err != nil {
		t.Fatalf("encode stale data handshake: %v", err)
	}
	zzgdAssertReadClosed(t, stale, 2*time.Second)
	if got := zzgdQueueLen(srv, sub); got != 0 {
		t.Fatalf("stale-generation socket entered new queue: len=%d", got)
	}

	// The new generation establishes its own data connection and serves traffic.
	newData := zzgdDataHandshake(t, ctrlAddr, sub, secret2)
	zzgdWaitUntil(t, 2*time.Second, "new generation data queued",
		func() bool { return zzgdQueueLen(srv, sub) == 1 })
	zzgdMockLaptop(t, newData, "NEW-GENERATION-BODY")

	resCh := zzgdDoRequestAsync(base, host)
	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("visitor request failed: %v", res.err)
		}
		if res.status != http.StatusOK {
			t.Fatalf("status=%d, want 200; body=%q", res.status, res.body)
		}
		if strings.TrimSpace(res.body) != "NEW-GENERATION-BODY" {
			t.Fatalf("visitor received %q, want NEW-GENERATION-BODY (request reached the wrong generation)", res.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("visitor request hung after new-generation setup")
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Start returned error after cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return within 5s after cancel")
	}
}

// A2: a data connection left queued by the old session is closed on eviction
// and can never be consumed by the re-registered session; only the new
// connection serves the visitor.
func TestZZGenDrain_A2_OldQueuedConnectionNeverConsumed(t *testing.T) {
	srv, cancel, errCh := zzgdStartReal(t, 200*time.Millisecond)
	defer cancel()

	ctrlAddr := srv.ControlAddr()
	base := zzgdHTTPBase(srv)
	const sub = "zzgda2"
	host := sub + "." + zzgdDomain

	ctrl1, resp1 := zzgdRegister(t, ctrlAddr, sub)
	secret1 := resp1.SessionSecret

	oldQueued := zzgdDataHandshake(t, ctrlAddr, sub, secret1)
	zzgdWaitUntil(t, 2*time.Second, "old queued connection parked",
		func() bool { return zzgdQueueLen(srv, sub) == 1 })

	// Old session goes away (control disconnect); its queue is torn down.
	_ = ctrl1.Close()
	zzgdWaitUntil(t, 2*time.Second, "old session gone",
		func() bool { return zzgdQueueLen(srv, sub) == -1 })
	zzgdAssertReadClosed(t, oldQueued, 2*time.Second)

	// New session on the same subdomain with its own queued connection.
	ctrl2, resp2 := zzgdRegister(t, ctrlAddr, sub)
	defer ctrl2.Close()
	newData := zzgdDataHandshake(t, ctrlAddr, sub, resp2.SessionSecret)
	zzgdWaitUntil(t, 2*time.Second, "new connection parked",
		func() bool { return zzgdQueueLen(srv, sub) == 1 })
	zzgdMockLaptop(t, newData, "SESSION-TWO-ONLY")

	resCh := zzgdDoRequestAsync(base, host)
	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("visitor request failed: %v", res.err)
		}
		if res.status != http.StatusOK {
			t.Fatalf("status=%d want 200 body=%q", res.status, res.body)
		}
		if strings.TrimSpace(res.body) != "SESSION-TWO-ONLY" {
			t.Fatalf("body=%q want SESSION-TWO-ONLY (old queued connection was consumed)", res.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("visitor hung")
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Start error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return within 5s")
	}
}

// A3: when shutdown starts while a visitor is waiting for a data connection,
// the request gets an immediate 503 instead of waiting the 5s timeout.
func TestZZGenDrain_A3_WaitingVisitorGetsImmediate503(t *testing.T) {
	srv, cancel, errCh := zzgdStartReal(t, time.Second)
	defer cancel()

	ctrlAddr := srv.ControlAddr()
	base := zzgdHTTPBase(srv)
	const sub = "zzgda3"
	host := sub + "." + zzgdDomain

	ctrl, _ := zzgdRegister(t, ctrlAddr, sub)
	defer ctrl.Close()
	// Intentionally no data connections: the visitor must wait.

	reqStart := time.Now()
	resCh := zzgdDoRequestAsync(base, host)
	zzgdWaitUntil(t, 2*time.Second, "visitor entered data wait",
		func() bool { return srv.WaitingVisitors() == 1 })

	stopAt := time.Now()
	if err := srv.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("visitor transport error during shutdown: %v", res.err)
		}
		if res.status != http.StatusServiceUnavailable {
			t.Fatalf("status=%d want 503; body=%q", res.status, res.body)
		}
		if d := time.Since(stopAt); d > time.Second {
			t.Fatalf("503 arrived %v after Stop (expected immediate)", d)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("waiting visitor did not receive 503 after shutdown")
	}
	if total := time.Since(reqStart); total > 3*time.Second {
		t.Fatalf("visitor waited %v before answering (should be cancelled immediately)", total)
	}

	// Start was running with an uncancelled context; the listener-close error
	// from the public server must be normalized into a graceful nil return.
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Start returned non-nil after external Stop: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not return after Stop")
	}

	// Stop must be idempotent.
	if err := srv.Stop(); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
}

// A4: racing a data connection becoming ready with shutdown must terminate the
// visitor with either a completed 200 (new connection won) or a 503 (shutdown
// won / generation revalidated) — never a hang or a forward into a dead epoch.
func TestZZGenDrain_A4_ShutdownDataReadyRace(t *testing.T) {
	for i := 0; i < 25; i++ {
		t.Run(fmt.Sprintf("iter-%02d", i), func(t *testing.T) {
			srv := NewServer(zzgdDomain, 0, 0)
			srv.SetShutdownTimeout(50 * time.Millisecond)
			defer srv.Stop()

			ts := httptest.NewServer(srv)
			defer ts.Close()

			sub := fmt.Sprintf("zzgda4-%d", i)
			ctrlC, ctrlS := net.Pipe()
			defer ctrlC.Close()
			if _, _, err := srv.registerSubdomain(ctrlS, sub); err != nil {
				t.Fatalf("register: %v", err)
			}
			client := zzgdLoad(t, srv, sub)

			laptop, serverData := net.Pipe()
			defer laptop.Close()
			zzgdMockLaptop(t, laptop, "RACEOK")

			resCh := zzgdDoRequestAsync(ts.URL, sub+"."+zzgdDomain)
			zzgdWaitUntil(t, 2*time.Second, "visitor waiting",
				func() bool { return srv.WaitingVisitors() == 1 })

			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				if !client.enqueueDataConn(serverData) {
					_ = serverData.Close()
				}
			}()
			go func() {
				defer wg.Done()
				_ = srv.Stop()
			}()
			wg.Wait()

			select {
			case res := <-resCh:
				if res.err != nil {
					t.Fatalf("visitor transport error: %v", res.err)
				}
				if res.status != http.StatusOK && res.status != http.StatusServiceUnavailable {
					t.Fatalf("unexpected status %d body=%q", res.status, res.body)
				}
				if res.status == http.StatusOK && strings.TrimSpace(res.body) != "RACEOK" {
					t.Fatalf("unexpected body %q", res.body)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("visitor hung during shutdown/data race")
			}
		})
	}
}

// A5 + A6: a bidirectionally-forwarded connection whose peer never disconnects
// must be force-closed after the drain grace; Start (driven by ctx cancel, the
// same chain as the CLI signal handler) must return within 5s; afterwards new
// control and public connections are refused.
func TestZZGenDrain_A5_StuckForwardForceClosedAndPortsClosed(t *testing.T) {
	srv, cancel, errCh := zzgdStartReal(t, 100*time.Millisecond)
	defer cancel()

	ctrlAddr := srv.ControlAddr()
	pubAddr := srv.PublicAddr()

	// Register a generation through a pipe control socket while Start serves
	// the real TCP listeners.
	ctrlC, ctrlS := net.Pipe()
	defer ctrlC.Close()
	const sub = "zzgda5"
	if _, _, err := srv.registerSubdomain(ctrlS, sub); err != nil {
		t.Fatalf("register: %v", err)
	}
	client := zzgdLoad(t, srv, sub)

	// Stuck data pair: server end queued, test holds the laptop end and never
	// answers or disconnects.
	laptop, serverData := net.Pipe()
	defer laptop.Close()
	client.dataConns <- serverData

	// Real raw visitor over the public listener.
	visitor, err := net.DialTimeout("tcp", pubAddr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial public listener: %v", err)
	}
	defer visitor.Close()
	if _, err := visitor.Write([]byte("GET / HTTP/1.1\r\nHost: " + sub + "." + zzgdDomain + "\r\n\r\n")); err != nil {
		t.Fatalf("write visitor request: %v", err)
	}

	// The laptop side must observe the forwarded request, proving the forward
	// entered bidirectional copy before shutdown.
	_ = laptop.SetReadDeadline(time.Now().Add(3 * time.Second))
	rbuf := make([]byte, 1024)
	n, err := laptop.Read(rbuf)
	if err != nil || n == 0 {
		t.Fatalf("laptop did not receive forwarded request: n=%d err=%v", n, err)
	}
	if !strings.Contains(string(rbuf[:n]), "GET /") {
		t.Fatalf("laptop received unexpected bytes: %q", rbuf[:n])
	}

	// Trigger the same ctx-cancel path the CLI uses on SIGINT/SIGTERM.
	t0 := time.Now()
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Start returned error during shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Start did not return within 5s (elapsed %v)", time.Since(t0))
	}
	if d := time.Since(t0); d > 5*time.Second {
		t.Fatalf("Start took %v, exceeds 5s budget", d)
	}
	t.Logf("A5: Start returned %.0fms after cancel", float64(time.Since(t0).Microseconds())/1000)

	// The stuck tunnel side and visitor side must both have been force-closed.
	zzgdAssertReadClosed(t, laptop, 2*time.Second)
	zzgdAssertReadClosed(t, visitor, 2*time.Second)

	// A6: after shutdown completed, new control connections fail.
	if c, derr := net.DialTimeout("tcp", ctrlAddr, 1*time.Second); derr == nil {
		_ = c.Close()
		t.Fatal("control listener still accepts connections after Stop")
	}

	// ...and new public HTTP requests cannot be established/served.
	hc := &http.Client{Timeout: 1 * time.Second}
	resp, herr := hc.Get("http://" + pubAddr + "/")
	if herr == nil {
		_ = resp.Body.Close()
		t.Fatal("public listener still serves HTTP requests after Stop")
	}
}

// A7 (control disconnect): closing the control connection removes the
// registration AND closes queued data connections; subsequent visitors get 502.
func TestZZGenDrain_A7_ControlDisconnectEvictsSessionAndQueue(t *testing.T) {
	srv := NewServer(zzgdDomain, 0, 0)
	defer srv.Stop()

	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctrlC, ctrlS := net.Pipe()
	go srv.handleControlConnection(ctrlS)
	if err := json.NewEncoder(ctrlC).Encode(protocol.TunnelRequest{
		Type:      protocol.TypeControl,
		Subdomain: "zzgda7",
	}); err != nil {
		t.Fatalf("encode register: %v", err)
	}
	var resp protocol.TunnelResponse
	if err := json.NewDecoder(ctrlC).Decode(&resp); err != nil {
		t.Fatalf("decode register: %v", err)
	}

	dataC, dataS := net.Pipe()
	go srv.handleControlConnection(dataS)
	if err := json.NewEncoder(dataC).Encode(protocol.TunnelRequest{
		Type:          protocol.TypeData,
		Subdomain:     "zzgda7",
		SessionSecret: resp.SessionSecret,
	}); err != nil {
		t.Fatalf("encode data: %v", err)
	}
	zzgdWaitUntil(t, 2*time.Second, "data connection parked",
		func() bool { return zzgdQueueLen(srv, "zzgda7") == 1 })

	// Control connection drops.
	_ = ctrlC.Close()
	zzgdWaitUntil(t, 2*time.Second, "registration removed",
		func() bool { return zzgdQueueLen(srv, "zzgda7") == -1 })
	// Queued data connection is invalidated together with the registration.
	zzgdAssertReadClosed(t, dataC, 2*time.Second)

	// A new visitor for the released subdomain gets an explicit 502.
	resCh := zzgdDoRequestAsync(ts.URL, "zzgda7."+zzgdDomain)
	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("visitor error: %v", res.err)
		}
		if res.status != http.StatusBadGateway {
			t.Fatalf("status=%d want 502; body=%q", res.status, res.body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("visitor request hung after session eviction")
	}

	_ = dataC.Close()
	_ = dataS.Close()
	_ = ctrlS.Close()
}

// A7 (heartbeat timeout): silence on the control connection triggers the same
// full invalidation path.
func TestZZGenDrain_A7_HeartbeatTimeoutEvictsSessionAndQueue(t *testing.T) {
	srv := NewServer(zzgdDomain, 0, 0)
	srv.SetControlTimeout(60 * time.Millisecond)
	defer srv.Stop()

	ctrlC, ctrlS := net.Pipe()
	defer ctrlC.Close()
	go srv.handleControlConnection(ctrlS)
	if err := json.NewEncoder(ctrlC).Encode(protocol.TunnelRequest{
		Type:      protocol.TypeControl,
		Subdomain: "zzgda7hb",
	}); err != nil {
		t.Fatalf("encode register: %v", err)
	}
	var resp protocol.TunnelResponse
	if err := json.NewDecoder(ctrlC).Decode(&resp); err != nil {
		t.Fatalf("decode register: %v", err)
	}

	dataC, dataS := net.Pipe()
	defer dataC.Close()
	defer dataS.Close()
	go srv.handleControlConnection(dataS)
	if err := json.NewEncoder(dataC).Encode(protocol.TunnelRequest{
		Type:          protocol.TypeData,
		Subdomain:     "zzgda7hb",
		SessionSecret: resp.SessionSecret,
	}); err != nil {
		t.Fatalf("encode data: %v", err)
	}
	zzgdWaitUntil(t, 2*time.Second, "data parked before heartbeat timeout",
		func() bool { return zzgdQueueLen(srv, "zzgda7hb") == 1 })

	// Client stays completely silent past the control timeout.
	zzgdWaitUntil(t, 2*time.Second, "zombie registration evicted by heartbeat timeout",
		func() bool { return zzgdQueueLen(srv, "zzgda7hb") == -1 })
	zzgdAssertReadClosed(t, dataC, 2*time.Second)
}

// The explicit SessionID wire alias is accepted as the generation identity.
func TestZZGenDrain_SessionIDAliasAccepted(t *testing.T) {
	srv := NewServer(zzgdDomain, 0, 0)
	defer srv.Stop()

	ctrlC, ctrlS := net.Pipe()
	defer ctrlC.Close()
	go srv.handleControlConnection(ctrlS)
	if err := json.NewEncoder(ctrlC).Encode(protocol.TunnelRequest{
		Type:      protocol.TypeControl,
		Subdomain: "zzgdid",
	}); err != nil {
		t.Fatal(err)
	}
	var resp protocol.TunnelResponse
	if err := json.NewDecoder(ctrlC).Decode(&resp); err != nil {
		t.Fatal(err)
	}

	dataC, dataS := net.Pipe()
	defer dataC.Close()
	defer dataS.Close()
	go srv.handleControlConnection(dataS)
	// Present ONLY the explicit SessionID field (no SessionSecret).
	if err := json.NewEncoder(dataC).Encode(protocol.TunnelRequest{
		Type:      protocol.TypeData,
		Subdomain: "zzgdid",
		SessionID: resp.SessionID,
	}); err != nil {
		t.Fatal(err)
	}
	zzgdWaitUntil(t, 2*time.Second, "SessionID-authenticated data parked",
		func() bool { return zzgdQueueLen(srv, "zzgdid") == 1 })
}

// Stop on a never-started server is safe and marks the server shutting down.
func TestZZGenDrain_StopWithoutStartIsSafe(t *testing.T) {
	srv := NewServer(zzgdDomain, 0, 0)
	if srv.isShuttingDown() {
		t.Fatal("fresh server should not be shutting down")
	}
	if err := srv.Stop(); err != nil {
		t.Fatalf("first Stop: %v", err)
	}
	if !srv.isShuttingDown() {
		t.Fatal("server should report shutting down after Stop")
	}
	if err := srv.Stop(); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown alias: %v", err)
	}
}
