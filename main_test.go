package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// startEchoServer starts a simple TCP echo server for testing targets.
func startEchoServer(t *testing.T) (net.Listener, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to start echo server: %v", err)
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()

	return ln, ln.Addr().String()
}

// startSilentServer starts a TCP server that accepts connections but never
// reads or writes, simulating a slow/stuck target.
func startSilentServer(t *testing.T) (net.Listener, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to start silent server: %v", err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
		}
	}()
	return ln, ln.Addr().String()
}

// startTestSocksServer starts the SOCKS5 server on a random port.
func startTestSocksServer(t *testing.T, user, password string, drain time.Duration) (*Server, string) {
	t.Helper()
	srv, err := NewServer("127.0.0.1:0", user, password, drain)
	if err != nil {
		t.Fatalf("failed to create server: %v", err)
	}
	go srv.Serve()
	return srv, srv.Addr()
}

// closedPortAddr returns an address on 127.0.0.1 that is not listening.
func closedPortAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to reserve port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// socks5HandshakeClient performs the method negotiation (and auth) phase.
func socks5HandshakeClient(conn net.Conn, user, password string) error {
	if user != "" || password != "" {
		// Method 0x02: USERNAME/PASSWORD
		if _, err := conn.Write([]byte{0x05, 0x01, 0x02}); err != nil {
			return err
		}
		resp := make([]byte, 2)
		if _, err := io.ReadFull(conn, resp); err != nil {
			return err
		}
		if resp[0] != 0x05 || resp[1] != 0x02 {
			return fmt.Errorf("unexpected auth method response: %v", resp)
		}

		// Auth subnegotiation (RFC 1929)
		// VER(1) | ULEN(1) | UNAME | PLEN(1) | PASSWD
		buf := []byte{0x01, byte(len(user))}
		buf = append(buf, []byte(user)...)
		buf = append(buf, byte(len(password)))
		buf = append(buf, []byte(password)...)
		if _, err := conn.Write(buf); err != nil {
			return err
		}
		authResp := make([]byte, 2)
		if _, err := io.ReadFull(conn, authResp); err != nil {
			return err
		}
		if authResp[1] != 0x00 {
			return fmt.Errorf("authentication failed: status %d", authResp[1])
		}
		return nil
	}

	// Method 0x00: NO AUTHENTICATION REQUIRED
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return err
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return err
	}
	if resp[0] != 0x05 || resp[1] != 0x00 {
		return fmt.Errorf("unexpected method response: %v", resp)
	}
	return nil
}

// socks5Request sends a CONNECT request and returns the reply code.
func socks5Request(conn net.Conn, targetAddr string) (byte, error) {
	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return 0, err
	}
	var port int
	fmt.Sscanf(portStr, "%d", &port)

	ip := net.ParseIP(host)
	var req []byte
	if ip4 := ip.To4(); ip4 != nil {
		req = []byte{0x05, 0x01, 0x00, socks5AtypIP4}
		req = append(req, ip4...)
	} else {
		req = []byte{0x05, 0x01, 0x00, socks5AtypDomain, byte(len(host))}
		req = append(req, []byte(host)...)
	}
	req = append(req, byte(port>>8), byte(port&0xFF))

	if _, err := conn.Write(req); err != nil {
		return 0, err
	}

	// Reply: VER REP RSV ATYP ... ; read the fixed 4-byte head first.
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		return 0, fmt.Errorf("read connect reply failed: %w", err)
	}
	rep := head[1]
	var rest int
	switch head[3] {
	case socks5AtypIP4:
		rest = 4 + 2
	case socks5AtypIP6:
		rest = 16 + 2
	case socks5AtypDomain:
		lenBuf := make([]byte, 1)
		if _, err := io.ReadFull(conn, lenBuf); err != nil {
			return rep, err
		}
		rest = int(lenBuf[0]) + 2
	}
	if rest > 0 {
		if _, err := io.ReadFull(conn, make([]byte, rest)); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

func socks5Connect(proxyAddr, targetAddr, user, password string) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", proxyAddr, 3*time.Second)
	if err != nil {
		return nil, err
	}
	if err := socks5HandshakeClient(conn, user, password); err != nil {
		conn.Close()
		return nil, err
	}
	rep, err := socks5Request(conn, targetAddr)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if rep != 0x00 {
		conn.Close()
		return nil, fmt.Errorf("connect failed with code %d", rep)
	}
	return conn, nil
}

func TestSocksServerNoAuth(t *testing.T) {
	echoLn, echoAddr := startEchoServer(t)
	defer echoLn.Close()

	srv, proxyAddr := startTestSocksServer(t, "", "", 10*time.Second)
	defer srv.ForceClose()

	client, err := socks5Connect(proxyAddr, echoAddr, "", "")
	if err != nil {
		t.Fatalf("socks5Connect failed: %v", err)
	}
	defer client.Close()

	msg := []byte("hello modern socksserver")
	if _, err := client.Write(msg); err != nil {
		t.Fatalf("failed to write message: %v", err)
	}

	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(client, buf); err != nil {
		t.Fatalf("failed to read echoed message: %v", err)
	}

	if !bytes.Equal(buf, msg) {
		t.Fatalf("expected %q, got %q", string(msg), string(buf))
	}
}

func TestSocksServerWithAuthSuccess(t *testing.T) {
	echoLn, echoAddr := startEchoServer(t)
	defer echoLn.Close()

	srv, proxyAddr := startTestSocksServer(t, "alice", "secret123", 10*time.Second)
	defer srv.ForceClose()

	client, err := socks5Connect(proxyAddr, echoAddr, "alice", "secret123")
	if err != nil {
		t.Fatalf("socks5Connect with auth failed: %v", err)
	}
	defer client.Close()

	msg := []byte("authenticated traffic check")
	if _, err := client.Write(msg); err != nil {
		t.Fatalf("failed to write message: %v", err)
	}

	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(client, buf); err != nil {
		t.Fatalf("failed to read echoed message: %v", err)
	}

	if !bytes.Equal(buf, msg) {
		t.Fatalf("expected %q, got %q", string(msg), string(buf))
	}
}

func TestSocksServerWithAuthFailure(t *testing.T) {
	echoLn, echoAddr := startEchoServer(t)
	defer echoLn.Close()

	srv, proxyAddr := startTestSocksServer(t, "alice", "secret123", 10*time.Second)
	defer srv.ForceClose()

	_, err := socks5Connect(proxyAddr, echoAddr, "alice", "wrongpass")
	if err == nil {
		t.Fatal("expected error with wrong password, but succeeded")
	}
}

func TestSocksServerConcurrent(t *testing.T) {
	echoLn, echoAddr := startEchoServer(t)
	defer echoLn.Close()

	srv, proxyAddr := startTestSocksServer(t, "", "", 10*time.Second)
	defer srv.ForceClose()

	var wg sync.WaitGroup
	concurrentClients := 10

	for i := 0; i < concurrentClients; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			client, err := socks5Connect(proxyAddr, echoAddr, "", "")
			if err != nil {
				t.Errorf("client %d connect failed: %v", id, err)
				return
			}
			defer client.Close()

			msg := []byte(fmt.Sprintf("concurrent message from %d", id))
			if _, err := client.Write(msg); err != nil {
				t.Errorf("client %d write failed: %v", id, err)
				return
			}

			buf := make([]byte, len(msg))
			if _, err := io.ReadFull(client, buf); err != nil {
				t.Errorf("client %d read failed: %v", id, err)
				return
			}

			if !bytes.Equal(buf, msg) {
				t.Errorf("client %d expected %q, got %q", id, string(msg), string(buf))
			}
		}(i)
	}

	wg.Wait()
}

// TestDialFailureSendsFailReply verifies that an unreachable target produces
// a SOCKS5 failure reply (not a success reply followed by a reset).
func TestDialFailureSendsFailReply(t *testing.T) {
	srv, proxyAddr := startTestSocksServer(t, "", "", 10*time.Second)
	defer srv.ForceClose()

	target := closedPortAddr(t)

	conn, err := net.DialTimeout("tcp", proxyAddr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial proxy failed: %v", err)
	}
	defer conn.Close()

	if err := socks5HandshakeClient(conn, "", ""); err != nil {
		t.Fatalf("handshake failed: %v", err)
	}
	rep, err := socks5Request(conn, target)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if rep == socks5RepSucceeded {
		t.Fatal("expected failure reply for unreachable target, got success")
	}
	if rep != socks5RepConnRefused {
		t.Logf("reply code %d (expected %d for refused connection, other failure codes are acceptable)", rep, socks5RepConnRefused)
	}
}

// TestHandshakeFailureDoesNotDial verifies that a failed handshake/request
// parse never triggers a dial to the target.
func TestHandshakeFailureDoesNotDial(t *testing.T) {
	srv, proxyAddr := startTestSocksServer(t, "", "", 10*time.Second)
	defer srv.ForceClose()

	// Target listener that records any incoming connection.
	targetLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to start target listener: %v", err)
	}
	defer targetLn.Close()
	dialed := make(chan struct{}, 1)
	go func() {
		for {
			conn, err := targetLn.Accept()
			if err != nil {
				return
			}
			dialed <- struct{}{}
			conn.Close()
		}
	}()

	// Send garbage instead of a valid SOCKS5 handshake.
	conn, err := net.DialTimeout("tcp", proxyAddr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial proxy failed: %v", err)
	}
	_, _ = conn.Write([]byte{0x09, 0x01, 0x00})
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.ReadFull(conn, make([]byte, 1)) // server should just close
	conn.Close()

	// Valid handshake, then a malformed request (bad version).
	conn2, err := net.DialTimeout("tcp", proxyAddr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial proxy failed: %v", err)
	}
	if err := socks5HandshakeClient(conn2, "", ""); err != nil {
		t.Fatalf("handshake failed: %v", err)
	}
	_, _ = conn2.Write([]byte{0x04, 0x01, 0x00, socks5AtypIP4, 127, 0, 0, 1, 0, 80})
	_ = conn2.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.ReadFull(conn2, make([]byte, 1))
	conn2.Close()

	select {
	case <-dialed:
		t.Fatal("target was dialed despite handshake/request failure")
	case <-time.After(500 * time.Millisecond):
	}
}

// TestDrainAllowsInflightToFinish verifies that an established connection
// keeps working and finishes normally within the drain window.
func TestDrainAllowsInflightToFinish(t *testing.T) {
	echoLn, echoAddr := startEchoServer(t)
	defer echoLn.Close()

	srv, proxyAddr := startTestSocksServer(t, "", "", 3*time.Second)

	client, err := socks5Connect(proxyAddr, echoAddr, "", "")
	if err != nil {
		t.Fatalf("socks5Connect failed: %v", err)
	}
	defer client.Close()

	shutdownDone := make(chan struct{})
	go func() {
		srv.Shutdown()
		close(shutdownDone)
	}()

	// Give the shutdown a moment to close the listener and start draining.
	time.Sleep(200 * time.Millisecond)

	// The in-flight connection must still complete its transfer.
	msg := []byte("drain me gently")
	if _, err := client.Write(msg); err != nil {
		t.Fatalf("write during drain failed: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(client, buf); err != nil {
		t.Fatalf("read during drain failed: %v", err)
	}
	if !bytes.Equal(buf, msg) {
		t.Fatalf("expected %q, got %q", string(msg), string(buf))
	}

	// Client finishes inside the window; shutdown should complete.
	client.Close()
	select {
	case <-shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not complete after in-flight connection finished")
	}
	if n := srv.activeConns(); n != 0 {
		t.Fatalf("expected 0 active connections after shutdown, got %d", n)
	}
}

// TestDrainTimeoutForceCloses verifies that connections still active when
// the drain window expires are closed.
func TestDrainTimeoutForceCloses(t *testing.T) {
	silentLn, silentAddr := startSilentServer(t)
	defer silentLn.Close()

	srv, proxyAddr := startTestSocksServer(t, "", "", 300*time.Millisecond)

	client, err := socks5Connect(proxyAddr, silentAddr, "", "")
	if err != nil {
		t.Fatalf("socks5Connect failed: %v", err)
	}
	defer client.Close()

	start := time.Now()
	shutdownDone := make(chan struct{})
	go func() {
		srv.Shutdown()
		close(shutdownDone)
	}()

	// The silent target never responds; the connection must be force-closed
	// shortly after the drain window expires.
	_ = client.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, err = client.Read(make([]byte, 1))
	if err == nil {
		t.Fatal("expected read to fail after force close, got data")
	}
	elapsed := time.Since(start)
	if elapsed > 5*time.Second {
		t.Fatalf("connection was not closed in reasonable time: %s", elapsed)
	}

	select {
	case <-shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not complete after force close")
	}
	if n := srv.activeConns(); n != 0 {
		t.Fatalf("expected 0 active connections after shutdown, got %d", n)
	}
}

// TestSecondSignalForceClose verifies that ForceClose during draining closes
// in-flight connections immediately without waiting for the window.
func TestSecondSignalForceClose(t *testing.T) {
	silentLn, silentAddr := startSilentServer(t)
	defer silentLn.Close()

	srv, proxyAddr := startTestSocksServer(t, "", "", 30*time.Second)

	client, err := socks5Connect(proxyAddr, silentAddr, "", "")
	if err != nil {
		t.Fatalf("socks5Connect failed: %v", err)
	}
	defer client.Close()

	shutdownDone := make(chan struct{})
	go func() {
		srv.Shutdown()
		close(shutdownDone)
	}()

	// Let the drain start, then simulate the second signal.
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	srv.ForceClose()

	select {
	case <-shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown still waiting for drain window after force close")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("force close took too long: %s", elapsed)
	}

	_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected client connection to be closed after force close")
	}
	if n := srv.activeConns(); n != 0 {
		t.Fatalf("expected 0 active connections after force close, got %d", n)
	}
}

// TestNewConnRejectedDuringDrain verifies that new TCP connections are
// refused (not left hanging) once shutdown begins.
func TestNewConnRejectedDuringDrain(t *testing.T) {
	silentLn, silentAddr := startSilentServer(t)
	defer silentLn.Close()

	srv, proxyAddr := startTestSocksServer(t, "", "", 2*time.Second)

	client, err := socks5Connect(proxyAddr, silentAddr, "", "")
	if err != nil {
		t.Fatalf("socks5Connect failed: %v", err)
	}
	defer client.Close()

	go srv.Shutdown()

	// The listener is closed by Shutdown; new dials must be refused quickly.
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", proxyAddr, 500*time.Millisecond)
		if err != nil {
			break // refused: listener is closed
		}
		conn.Close()
		if time.Now().After(deadline) {
			t.Fatal("new connections were still accepted 5s after shutdown began")
		}
		time.Sleep(50 * time.Millisecond)
	}
	srv.ForceClose()
	srv.Wait()
}

// TestConcurrentShutdownNoLeftovers verifies that after shutdown with many
// concurrent connections, no connections or handler goroutines remain.
func TestConcurrentShutdownNoLeftovers(t *testing.T) {
	echoLn, echoAddr := startEchoServer(t)
	defer echoLn.Close()

	srv, proxyAddr := startTestSocksServer(t, "", "", 2*time.Second)

	const numClients = 10
	clients := make([]net.Conn, 0, numClients)
	for i := 0; i < numClients; i++ {
		client, err := socks5Connect(proxyAddr, echoAddr, "", "")
		if err != nil {
			t.Fatalf("client %d connect failed: %v", i, err)
		}
		clients = append(clients, client)
	}

	// Half of the clients finish their transfer and close (drained
	// normally); the other half stay open and hit the drain window.
	var wg sync.WaitGroup
	for i := 0; i < numClients/2; i++ {
		wg.Add(1)
		go func(c net.Conn, id int) {
			defer wg.Done()
			msg := []byte(fmt.Sprintf("bye from %d", id))
			if _, err := c.Write(msg); err != nil {
				t.Errorf("client %d write failed: %v", id, err)
				return
			}
			if _, err := io.ReadFull(c, make([]byte, len(msg))); err != nil {
				t.Errorf("client %d read failed: %v", id, err)
				return
			}
			c.Close()
		}(clients[i], i)
	}
	wg.Wait()

	srv.Shutdown() // drain window closes the remaining idle connections
	srv.Wait()

	for _, c := range clients {
		c.Close()
	}
	if n := srv.activeConns(); n != 0 {
		t.Fatalf("expected 0 active connections after shutdown, got %d", n)
	}
}
