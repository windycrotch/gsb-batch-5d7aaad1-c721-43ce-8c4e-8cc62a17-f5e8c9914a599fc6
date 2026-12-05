// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/gardener/oidc-webhook-authenticator/internal/filters"
	"github.com/gardener/oidc-webhook-authenticator/internal/lifecycle"
)

type fakeShutdownMarker struct {
	gate   *lifecycle.Gate
	marked chan struct{}
}

func newFakeShutdownMarker(gate *lifecycle.Gate) *fakeShutdownMarker {
	return &fakeShutdownMarker{
		gate:   gate,
		marked: make(chan struct{}),
	}
}

func (f *fakeShutdownMarker) MarkShuttingDown() {
	f.gate.MarkShuttingDown()
	close(f.marked)
}

// testCertificate generates a self-signed server certificate for 127.0.0.1.
func testCertificate(t *testing.T) tls.Certificate {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("creating certificate: %v", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})

	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("loading key pair: %v", err)
	}
	return cert
}

// newTestServer creates an https server bound to a reserved ephemeral port. It
// does not start serving: the tests run runServer themselves, which is the only
// goroutine allowed to call ListenAndServeTLS on the returned server. Starting
// a second Serve on the same *http.Server would race on its internal state.
func newTestServer(t *testing.T, handler http.Handler) (*http.Server, string) {
	t.Helper()
	addr := suggestTestAddr(t)
	srv := &http.Server{
		Addr:      addr,
		Handler:   handler,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{testCertificate(t)}, MinVersion: tls.VersionTLS12},
	}
	return srv, addr
}

// suggestTestAddr reserves a free loopback port and returns its address. The
// temporary listener is closed immediately so that runServer can bind the same
// address; this mirrors the suggestLocalPort helper used by the mock IDP.
func suggestTestAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserving test port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("releasing reserved test port: %v", err)
	}
	return addr
}

// waitForReady blocks until something accepts TCP connections on addr, so that
// tests only issue requests after runServer has started listening.
func waitForReady(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("server %q did not become ready in time", addr)
}

func testClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, //nolint:gosec
		Timeout:   30 * time.Second,
	}
}

func postValidateToken(t *testing.T, addr string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "https://"+addr+"/validate-token", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	return testClient().Do(req)
}

// TestRunServerRejectsNewRequestsWith503AfterShutdown verifies that after the
// termination signal the /validate-token handler answers new requests with 503
// while the marker was used to flip the shared gate.
func TestRunServerRejectsNewRequestsWith503AfterShutdown(t *testing.T) {
	gate := lifecycle.NewGate()
	marker := newFakeShutdownMarker(gate)
	inFlight := newInFlightTracker()

	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler = filters.WithShutdownGate(gate, handler)
	handler = inFlight.track(handler)

	srv, addr := newTestServer(t, handler)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runServer(ctx, srv, marker, inFlight) }()
	waitForReady(t, addr)

	// sanity: serving before shutdown
	resp, err := postValidateToken(t, addr)
	if err != nil {
		t.Fatalf("request before shutdown: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 before shutdown, got %d", resp.StatusCode)
	}

	cancel()
	<-marker.marked

	// new requests must be rejected with 503 while the server is draining; the
	// listener stays open so the connection is accepted and an actual response
	// is returned instead of a connection error.
	resp, err = postValidateToken(t, addr)
	if err != nil {
		t.Fatalf("request after shutdown: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 after shutdown, got %d", resp.StatusCode)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServer returned error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runServer did not return after shutdown")
	}
}

// TestRunServerWaitsForInFlightRequestsWithinGracePeriod verifies that requests
// already being handled when shutdown starts are allowed to finish within the
// 5 second grace period.
func TestRunServerWaitsForInFlightRequestsWithinGracePeriod(t *testing.T) {
	gate := lifecycle.NewGate()
	marker := newFakeShutdownMarker(gate)
	inFlight := newInFlightTracker()

	started := make(chan struct{})
	release := make(chan struct{})
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusOK)
	})
	handler = inFlight.track(handler)

	srv, addr := newTestServer(t, handler)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runServer(ctx, srv, marker, inFlight) }()
	waitForReady(t, addr)

	respCh := make(chan *http.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := postValidateToken(t, addr)
		if err != nil {
			errCh <- err
			return
		}
		respCh <- resp
	}()

	<-started
	cancel()
	<-marker.marked

	// the in-flight request must still be pending shortly after shutdown
	select {
	case <-respCh:
		t.Fatal("in-flight request finished before it was released")
	case err := <-errCh:
		t.Fatalf("in-flight request failed early: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	close(release)

	select {
	case resp := <-respCh:
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected in-flight request to finish with 200, got %d", resp.StatusCode)
		}
	case err := <-errCh:
		t.Fatalf("in-flight request errored: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("in-flight request did not finish after release")
	}

	// Even though the request finished, the server keeps accepting new requests
	// (answering 503) until the full grace period elapses.
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServer returned error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runServer did not return")
	}
}

// TestRunServerClosesConnectionsAfterGracePeriod verifies that an in-flight
// request exceeding the 5 second grace period is abandoned: the client observes
// a failed/reset connection instead of a response.
func TestRunServerClosesConnectionsAfterGracePeriod(t *testing.T) {
	gate := lifecycle.NewGate()
	marker := newFakeShutdownMarker(gate)
	inFlight := newInFlightTracker()

	started := make(chan struct{})
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		// block well beyond the 5s grace period; the connection must be closed
		// before this handler returns
		time.Sleep(30 * time.Second)
		w.WriteHeader(http.StatusOK)
	})
	handler = inFlight.track(handler)

	srv, addr := newTestServer(t, handler)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runServer(ctx, srv, marker, inFlight) }()
	waitForReady(t, addr)

	errCh := make(chan error, 1)
	go func() {
		resp, err := postValidateToken(t, addr)
		if err != nil {
			errCh <- err
			return
		}
		_ = resp.Body.Close()
		errCh <- nil
	}()

	<-started
	begin := time.Now()
	cancel()
	<-marker.marked

	select {
	case err := <-errCh:
		elapsed := time.Since(begin)
		if err == nil {
			t.Fatal("expected the connection of the overdue request to be closed")
		}
		if elapsed > shutdownGracePeriod+5*time.Second {
			t.Fatalf("connection was closed too late: %v", elapsed)
		}
		if elapsed < shutdownGracePeriod-time.Second {
			t.Fatalf("connection was closed before the grace period elapsed: %v", elapsed)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("overdue request was not abandoned within the expected time")
	}

	select {
	case err := <-done:
		// runServer reports the timeout; what matters is that it returned and
		// forcibly closed the server.
		if err == nil {
			t.Fatal("expected runServer to report the shutdown timeout")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runServer did not return after the grace period")
	}
}

// TestShutdownGracePeriodIsFiveSeconds pins the required grace period.
func TestShutdownGracePeriodIsFiveSeconds(t *testing.T) {
	if shutdownGracePeriod != 5*time.Second {
		t.Fatalf("expected a 5s shutdown grace period, got %v", shutdownGracePeriod)
	}
}
