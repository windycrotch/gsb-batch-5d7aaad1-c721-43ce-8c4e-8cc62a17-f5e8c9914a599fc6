package http

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/reugn/auth-server/internal/auth"
	"github.com/reugn/auth-server/internal/config"
	"github.com/reugn/auth-server/internal/repository"
	"golang.org/x/time/rate"
)

// ---- test harness ----

// newTestServer builds a Server with the given terminal handler and a
// generous default rate limiter. Lifecycle channels are initialised so the
// Server's Shutdown method can be driven directly.
func newTestServer(t *testing.T, handler http.Handler) *Server {
	t.Helper()
	return &Server{
		version:      "test-version",
		address:      "127.0.0.1:0",
		rateLimiter:  NewIPRateLimiter(rate.Limit(1_000_000), 1_000_000),
		whiteList:    NewWhiteListManager(mustNewWL(t, nil)),
		drainTimeout: 2 * time.Second,
		readyCh:      make(chan struct{}),
		shutdownCh:   make(chan struct{}),
		testHandler:  handler,
	}
}

// startHarness listens on an ephemeral port and runs Server.ServeListener in
// the background. Cleanup cancels the run context and shuts the server down
// with a bounded timeout.
func startHarness(t *testing.T, srv *Server) (baseURL string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_ = srv.ServeListener(ctx, listener)
	}()
	if err := srv.AwaitReady(context.Background()); err != nil {
		t.Fatalf("server not ready: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutdownCancel()
		_ = srv.Shutdown(shutdownCtx)
	})
	return "http://" + listener.Addr().String()
}

func mustGet(t *testing.T, url string) *http.Response {
	t.Helper()
	resp, err := http.DefaultClient.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	return resp
}

func drainBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(body)
}

// slowHandler returns a handler that signals entry once and then waits for
// release or request-context cancellation before writing 200.
func slowHandler(entered chan struct{}, release <-chan struct{}) http.Handler {
	var once sync.Once
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(entered) })
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "done")
	})
}

// ---- bucket reclamation over HTTP ----

// TestHTTP_RecountAfterIdleEviction drives the real middleware + janitor:
// an exhausted bucket yields 429; after idle eviction the same client IP is
// served by a fresh bucket and is allowed again.
func TestHTTP_RecountAfterIdleEviction(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "ok")
	})
	srv := newTestServer(t, handler)
	srv.rateLimiter = NewIPRateLimiter(rate.Limit(1), 1,
		WithIdleTTL(120*time.Millisecond))
	srv.sweepInterval = 20 * time.Millisecond

	baseURL := startHarness(t, srv)

	// Fresh bucket admits the first request.
	resp := mustGet(t, baseURL+"/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first request status = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	// The burst bucket is now exhausted.
	resp = mustGet(t, baseURL+"/")
	if resp.StatusCode != http.StatusTooManyRequests {
		body := drainBody(t, resp)
		t.Fatalf("second request status = %d (%s), want 429", resp.StatusCode, body)
	}
	resp.Body.Close()

	// The background sweep reclaims the idle 127.0.0.1 bucket.
	waitFor(t, 3*time.Second,
		func() bool { return !srv.rateLimiter.BucketExists("127.0.0.1") },
		"idle bucket to be reclaimed")

	// A new bucket is created and counting restarts.
	resp = mustGet(t, baseURL+"/")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("request after eviction status = %d, want 200", resp.StatusCode)
	}
}

// ---- white-list hot reload over HTTP ----

// TestHTTP_WhitelistHotReload verifies through real HTTP requests that a
// reload changes the decision for new requests immediately, and that a
// failed reload keeps enforcing the previous list.
func TestHTTP_WhitelistHotReload(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "service_config.yml")

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := newTestServer(t, handler)
	srv.rateLimiter = NewIPRateLimiter(rate.Limit(1), 1)
	srv.configPath = configPath // no reloadInterval: reload is driven explicitly

	baseURL := startHarness(t, srv)

	// Start with loopback whitelisted: the limiter is bypassed for every request.
	writeWhitelistConfig(t, configPath, []string{"127.0.0.1"})
	if err := srv.ReloadWhiteList(); err != nil {
		t.Fatalf("initial reload: %v", err)
	}
	for i := 0; i < 5; i++ {
		resp := mustGet(t, baseURL+"/")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("whitelisted request %d status = %d, want 200", i, resp.StatusCode)
		}
		resp.Body.Close()
	}

	// Switch to a list that does not cover loopback: the exhausted-burst
	// limiter starts rejecting with 429.
	writeWhitelistConfig(t, configPath, []string{"203.0.113.7"})
	if err := srv.ReloadWhiteList(); err != nil {
		t.Fatalf("switch reload: %v", err)
	}
	assertBurstProduces429(t, baseURL, 10)

	// A broken config fails to parse; the previous (foreign-only) list stays
	// active, so rate limiting continues to apply.
	if err := os.WriteFile(configPath, []byte("broken: yaml: [unclosed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := srv.ReloadWhiteList(); err == nil {
		t.Fatal("expected error when reloading malformed config")
	}
	assertBurstProduces429(t, baseURL, 10)

	// Recover and switch back to loopback: all requests succeed immediately
	// regardless of the limiter's exhausted state.
	writeWhitelistConfig(t, configPath, []string{"127.0.0.1"})
	if err := srv.ReloadWhiteList(); err != nil {
		t.Fatalf("recovery reload: %v", err)
	}
	for i := 0; i < 5; i++ {
		resp := mustGet(t, baseURL+"/")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("re-whitelisted request %d status = %d, want 200", i, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

// assertBurstProduces429 fires n rapid requests and requires at least one 429
// and no status outside {200, 429}.
func assertBurstProduces429(t *testing.T, baseURL string, n int) {
	t.Helper()
	saw429 := false
	for i := 0; i < n; i++ {
		resp, err := http.DefaultClient.Get(baseURL + "/")
		if err != nil {
			t.Fatalf("burst request %d: %v", i, err)
		}
		switch resp.StatusCode {
		case http.StatusTooManyRequests:
			saw429 = true
		case http.StatusOK:
		default:
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("burst request %d unexpected status %d: %s", i, resp.StatusCode, body)
		}
		resp.Body.Close()
	}
	if !saw429 {
		t.Fatal("expected at least one 429 from the rate limiter burst")
	}
}

// TestHTTP_ConcurrentReloadInterleaving runs concurrent request load while
// config rewrites and atomic reloads happen continuously. It asserts every
// response is well-formed and (under -race) the swap is race-free.
func TestHTTP_ConcurrentReloadInterleaving(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "service_config.yml")
	writeWhitelistConfig(t, configPath, []string{"127.0.0.1"})

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := newTestServer(t, handler)
	srv.rateLimiter = NewIPRateLimiter(rate.Limit(1_000_000), 1_000_000)
	srv.configPath = configPath
	srv.reloadInterval = 20 * time.Millisecond // polling reload joins the churn

	baseURL := startHarness(t, srv)

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Continuous file rewrites + direct atomic reloads.
	wg.Add(1)
	go func() {
		defer wg.Done()
		i := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			if i%2 == 0 {
				writeWhitelistConfig(t, configPath, []string{"127.0.0.1"})
			} else {
				writeWhitelistConfig(t, configPath, []string{"203.0.113.55"})
			}
			// The server's poller may concurrently observe a half-written
			// file; failed reloads are retained and logged by the manager.
			_, _ = srv.whiteList.ReloadFromFile(configPath)
			i++
		}
	}()

	// Concurrent request workers.
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client := &http.Client{Timeout: 5 * time.Second}
			for i := 0; i < 100; i++ {
				resp, err := client.Get(baseURL + "/")
				if err != nil {
					t.Errorf("concurrent request error: %v", err)
					return
				}
				if resp.StatusCode != http.StatusOK {
					t.Errorf("concurrent request status = %d, want 200", resp.StatusCode)
				}
				resp.Body.Close()
			}
		}()
	}

	time.Sleep(1500 * time.Millisecond)
	close(stop)
	wg.Wait()
}

// TestInFlightRequest_UnaffectedByReload proves a request already being
// processed keeps running to completion even while the whitelist is
// reloaded (including a failed reload) underneath it.
func TestInFlightRequest_UnaffectedByReload(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "service_config.yml")
	writeWhitelistConfig(t, configPath, []string{"127.0.0.1"})

	entered := make(chan struct{})
	release := make(chan struct{})
	srv := newTestServer(t, slowHandler(entered, release))
	srv.configPath = configPath

	baseURL := startHarness(t, srv)
	if err := srv.ReloadWhiteList(); err != nil {
		t.Fatalf("initial reload: %v", err)
	}

	type callResult struct {
		status int
		err    error
	}
	resultCh := make(chan callResult, 1)
	go func() {
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Get(baseURL + "/slow")
		if err != nil {
			resultCh <- callResult{err: err}
			return
		}
		defer resp.Body.Close()
		resultCh <- callResult{status: resp.StatusCode}
	}()

	<-entered

	// Reload while the request is in flight: one failure and one successful
	// switch to a list that would deny loopback for NEW requests.
	if err := os.WriteFile(configPath, []byte("bad: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := srv.ReloadWhiteList(); err == nil {
		t.Error("expected malformed-config reload to fail")
	}
	writeWhitelistConfig(t, configPath, []string{"203.0.113.9"})
	if err := srv.ReloadWhiteList(); err != nil {
		t.Fatalf("switch reload: %v", err)
	}

	// Let the in-flight request finish normally.
	close(release)
	select {
	case result := <-resultCh:
		if result.err != nil {
			t.Fatalf("in-flight request failed: %v", result.err)
		}
		if result.status != http.StatusOK {
			t.Fatalf("in-flight status = %d, want 200", result.status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight request did not complete after release")
	}
}

// ---- graceful shutdown ----

// TestShutdown_DrainsInFlightRequest verifies the drain window: a request
// that completes within the window returns 200, Shutdown returns nil and the
// listener stops accepting new connections.
func TestShutdown_DrainsInFlightRequest(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	srv := newTestServer(t, slowHandler(entered, release))
	srv.drainTimeout = 5 * time.Second

	baseURL := startHarness(t, srv)
	hostPort := strings.TrimPrefix(baseURL, "http://")

	type callResult struct {
		status int
		err    error
	}
	resultCh := make(chan callResult, 1)
	go func() {
		client := &http.Client{Timeout: 10 * time.Second}
		resp, err := client.Get(baseURL + "/slow")
		if err != nil {
			resultCh <- callResult{err: err}
			return
		}
		defer resp.Body.Close()
		resultCh <- callResult{status: resp.StatusCode}
	}()

	<-entered

	shutdownErrCh := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownErrCh <- srv.Shutdown(ctx)
	}()

	// Give Shutdown time to close the listener and enter the drain wait,
	// then complete the in-flight request inside the window.
	time.Sleep(100 * time.Millisecond)
	close(release)

	select {
	case result := <-resultCh:
		if result.err != nil {
			t.Fatalf("drained request failed: %v", result.err)
		}
		if result.status != http.StatusOK {
			t.Fatalf("drained request status = %d, want 200", result.status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request did not complete within the drain window")
	}

	select {
	case err := <-shutdownErrCh:
		if err != nil {
			t.Fatalf("Shutdown returned unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return after the drained request completed")
	}

	// The listener is closed: new connections are refused.
	conn, err := net.DialTimeout("tcp", hostPort, time.Second)
	if err == nil {
		_ = conn.Close()
		t.Fatal("new connection succeeded after Shutdown; listener should be closed")
	}
}

// TestShutdown_ForceClosesTimedOutRequest verifies that a request still
// unfinished when the drain deadline expires causes Shutdown to return the
// deadline error and the stuck connection to be closed.
func TestShutdown_ForceClosesTimedOutRequest(t *testing.T) {
	entered := make(chan struct{})
	block := make(chan struct{})
	srv := newTestServer(t, slowHandler(entered, block))

	baseURL := startHarness(t, srv)

	resultCh := make(chan error, 1)
	go func() {
		client := &http.Client{Timeout: 10 * time.Second}
		_, err := client.Get(baseURL + "/blocked")
		resultCh <- err
	}()

	<-entered

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	shutdownErr := srv.Shutdown(ctx)
	cancel()
	elapsed := time.Since(start)

	if !errors.Is(shutdownErr, context.DeadlineExceeded) {
		t.Fatalf("Shutdown error = %v, want context.DeadlineExceeded", shutdownErr)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("Shutdown took %s; force-close path must not hang", elapsed)
	}

	select {
	case err := <-resultCh:
		if err == nil {
			t.Fatal("blocked client request must fail when its connection is closed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked client request was not terminated after force-close")
	}

	// Background workers have been canceled and joined.
	srv.lifecycleMu.Lock()
	bgCtx := srv.bgCtx
	srv.lifecycleMu.Unlock()
	if bgCtx == nil || bgCtx.Err() == nil {
		t.Fatal("background context should be canceled after Shutdown")
	}
	waitWG := make(chan struct{})
	go func() {
		srv.bgWG.Wait()
		close(waitWG)
	}()
	select {
	case <-waitWG:
	case <-time.After(time.Second):
		t.Fatal("background WaitGroup did not drain after Shutdown")
	}

	// Unblock the handler if it is still waiting (its request context should
	// already be canceled by the forced connection close).
	close(block)
}

// TestShutdown_StopsBackgroundWorkers proves that after Shutdown no further
// bucket sweeps or white-list reloads run, even when their intervals are
// very short and time is advanced.
func TestShutdown_StopsBackgroundWorkers(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "service_config.yml")
	writeWhitelistConfig(t, configPath, []string{"10.0.0.1"})

	clock := newFakeClock()
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := newTestServer(t, handler)
	srv.rateLimiter = NewIPRateLimiter(rate.Limit(100), 10,
		WithIdleTTL(time.Second), WithClock(clock.Now))
	srv.sweepInterval = 10 * time.Millisecond
	srv.configPath = configPath
	srv.reloadInterval = 10 * time.Millisecond

	baseURL := startHarness(t, srv)

	// A tracked bucket and a confirmed poller reload.
	lease := srv.rateLimiter.Acquire("9.9.9.9")
	lease.Release()
	waitFor(t, time.Second, func() bool { return srv.whiteList.Allowed("10.0.0.1") },
		"poller to load initial white list")

	resp := mustGet(t, baseURL+"/")
	resp.Body.Close()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("clean Shutdown failed: %v", err)
	}
	wlPtrAfterShutdown := srv.whiteList.Current()

	// Advance the clock far past the idle TTL and wait through many sweep
	// intervals; a stopped janitor leaves the bucket in the map.
	clock.Advance(time.Hour)
	time.Sleep(200 * time.Millisecond)
	if !srv.rateLimiter.BucketExists("9.9.9.9") {
		t.Fatal("bucket was swept after Shutdown; the janitor must be stopped")
	}

	// Rewrite the config and wait through many reload intervals; a stopped
	// poller leaves the active snapshot untouched.
	writeWhitelistConfig(t, configPath, []string{"172.16.0.1"})
	time.Sleep(200 * time.Millisecond)
	if srv.whiteList.Current() != wlPtrAfterShutdown {
		t.Fatal("white list changed after Shutdown; the reloader must be stopped")
	}
	if srv.whiteList.Allowed("172.16.0.1") {
		t.Fatal("post-shutdown config must not affect the active white list")
	}
}

// ---- full wiring through NewServer ----

// TestNewServer_FullRoutes_E2E builds a real Server via NewServer with
// in-memory RSA keys and the local repository, then exercises health,
// version, token issuance and JWT authorization over HTTP.
func TestNewServer_FullRoutes_E2E(t *testing.T) {
	keys := generateTestKeys(t)

	// Point the local repository at the tracked sample config explicitly.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	localConfig := filepath.Join(wd, "..", "..", "config", "local_repository_config.yml")
	if _, err := os.Stat(localConfig); err != nil {
		t.Fatalf("local repository config missing at %s: %v", localConfig, err)
	}
	t.Setenv(repository.EnvLocalConfigPath, localConfig)

	cfg := config.NewServiceDefault()
	cfg.HTTP.Host = "127.0.0.1"
	cfg.HTTP.Port = 0
	cfg.HTTP.Rate.Tps = 10000
	cfg.HTTP.Rate.Size = 10000
	cfg.Runtime.WhitelistReloadInterval = config.Duration(time.Hour)
	cfg.Runtime.RateBucketIdleTTL = config.Duration(time.Hour)
	cfg.Runtime.RateBucketSweepInterval = config.Duration(time.Hour)
	cfg.Runtime.ShutdownDrainTimeout = config.Duration(2 * time.Second)
	cfg.Runtime.ConfigPath = filepath.Join(t.TempDir(), "no-such-config.yml")

	srv, err := NewServer("e2e-version", keys, cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Run(ctx) }()
	if err := srv.AwaitReady(context.Background()); err != nil {
		t.Fatalf("server ready: %v", err)
	}
	t.Cleanup(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutdownCancel()
		_ = srv.Shutdown(shutdownCtx)
	})
	baseURL := "http://" + srv.Addr().String()

	// /health
	resp := mustGet(t, baseURL+"/health")
	if body := drainBody(t, resp); body != "Ok" {
		t.Fatalf("/health body = %q, want Ok", body)
	}

	// /version
	resp = mustGet(t, baseURL+"/version")
	if body := drainBody(t, resp); body != "e2e-version" {
		t.Fatalf("/version body = %q, want e2e-version", body)
	}

	// /token without basic credentials -> 400
	resp, err = http.Get(baseURL + "/token")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("/token without auth status = %d, want 400", resp.StatusCode)
	}

	// /token with admin:1234 -> 200 and a JWT
	tokenReq, err := http.NewRequest(http.MethodGet, baseURL+"/token", nil)
	if err != nil {
		t.Fatal(err)
	}
	tokenReq.SetBasicAuth("admin", "1234")
	resp, err = http.DefaultClient.Do(tokenReq)
	if err != nil {
		t.Fatal(err)
	}
	tokenBody := drainBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/token status = %d body=%s", resp.StatusCode, tokenBody)
	}
	var tokenResp struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	if err := json.Unmarshal([]byte(tokenBody), &tokenResp); err != nil {
		t.Fatalf("decode token response: %v", err)
	}
	if tokenResp.AccessToken == "" || tokenResp.TokenType != "Bearer" {
		t.Fatalf("unexpected token response: %+v", tokenResp)
	}

	// /auth without a bearer token -> 401
	resp, err = http.Get(baseURL + "/auth")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/auth without token status = %d, want 401", resp.StatusCode)
	}

	// /auth with the issued token and direct-mode request details GET /health
	// (admin role is authorized for GET /health in local_repository_config.yml).
	authReq, err := http.NewRequest(http.MethodGet, baseURL+"/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	authReq.Header.Set("Authorization", "Bearer "+tokenResp.AccessToken)
	resp, err = http.DefaultClient.Do(authReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/auth with valid token status = %d, want 200", resp.StatusCode)
	}
}

// generateTestKeys creates an in-memory RSA key pair and returns auth.Keys.
func generateTestKeys(t *testing.T) *auth.Keys {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	privatePEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(privateKey),
	})
	publicDER, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
	if err != nil {
		t.Fatalf("marshal public key: %v", err)
	}
	publicPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "PUBLIC KEY",
		Bytes: publicDER,
	})
	keys, err := auth.NewKeysFromPem(privatePEM, publicPEM)
	if err != nil {
		t.Fatalf("NewKeysFromPem: %v", err)
	}
	return keys
}
