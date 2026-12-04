package agent

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tweag/credential-helper/api"
	"github.com/tweag/credential-helper/cache"
)

// blockingCache blocks in Retrieve until released, simulating a slow
// credential lookup while a request is in flight.
type blockingCache struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingCache() *blockingCache {
	return &blockingCache{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (c *blockingCache) Retrieve(context.Context, string) (api.GetCredentialsResponse, error) {
	c.once.Do(func() { close(c.entered) })
	<-c.release
	return api.GetCredentialsResponse{}, api.CacheMiss
}

func (c *blockingCache) Store(context.Context, api.CachableGetCredentialsResponse) error {
	return nil
}

func (c *blockingCache) Prune(context.Context) error {
	return nil
}

// serveInBackground starts Serve and returns a function that waits for it to
// return, or fails the test after a timeout.
func serveInBackground(t *testing.T, agent *CachingAgent) func() {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- agent.Serve(context.Background())
	}()
	return func() {
		t.Helper()
		select {
		case err := <-done:
			mustNoErr(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("Serve did not return within 10 seconds")
		}
	}
}

func writeRequest(t *testing.T, conn net.Conn, req string) {
	t.Helper()
	_, err := conn.Write([]byte(req))
	mustNoErr(t, err)
}

func readResponse(t *testing.T, conn net.Conn) string {
	t.Helper()
	mustNoErr(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	mustNoErr(t, err)
	return string(buf[:n])
}

// TestShutdownRespondsToInflightRequest verifies that a request that is being
// processed while shutdown is initiated still receives its response instead
// of being silently truncated.
func TestShutdownRespondsToInflightRequest(t *testing.T) {
	bc := newBlockingCache()
	cachingAgent, lis := setupWithCache(bc)
	waitForServe := serveInBackground(t, &cachingAgent)

	// start a request that blocks inside the cache
	inflight := lis.dial()
	writeErr := make(chan error, 1)
	go func() {
		// net.Pipe is synchronous: the write completes once the server reads it
		_, err := inflight.Write([]byte("{\"method\":\"retrieve\", \"payload\":\"foo\"}"))
		writeErr <- err
	}()
	select {
	case <-bc.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("request was not picked up by the agent")
	}

	// initiate shutdown while the first request is still in flight
	shutdownConn := lis.dial()
	writeRequest(t, shutdownConn, "{\"method\":\"shutdown\"}")
	mustEqual(t, "{\"status\":\"ok\"}\n", readResponse(t, shutdownConn))

	// let the in-flight request finish; it must get a clear response
	close(bc.release)
	mustEqual(t, "{\"status\":\"cache-miss\"}\n", readResponse(t, inflight))
	mustNoErr(t, <-writeErr)

	mustNoErr(t, inflight.Close())
	mustNoErr(t, shutdownConn.Close())
	waitForServe()
}

// TestShutdownClosesIdleConnections verifies that shutdown completes even
// when clients keep idle keep-alive connections open: the server closes them
// instead of hanging.
func TestShutdownClosesIdleConnections(t *testing.T) {
	cachingAgent, lis := setup()
	waitForServe := serveInBackground(t, &cachingAgent)

	// open a connection, perform one request, then keep it open (idle)
	idleConn := lis.dial()
	writeRequest(t, idleConn, "{\"method\":\"retrieve\", \"payload\":\"foo\"}")
	mustEqual(t, "{\"status\":\"cache-miss\"}\n", readResponse(t, idleConn))
	// set the deadline now: once the server closes the connection,
	// net.Pipe rejects further calls on it
	mustNoErr(t, idleConn.SetReadDeadline(time.Now().Add(10*time.Second)))

	// shut the agent down from a second connection
	shutdownConn := lis.dial()
	writeRequest(t, shutdownConn, "{\"method\":\"shutdown\"}")
	mustEqual(t, "{\"status\":\"ok\"}\n", readResponse(t, shutdownConn))

	// the idle connection must be closed by the server so shutdown can finish
	_, err := idleConn.Read(make([]byte, 1))
	mustErr(t, err)

	mustNoErr(t, idleConn.Close())
	mustNoErr(t, shutdownConn.Close())
	waitForServe()
}

// TestIdleTimeoutShutdown verifies that the agent shuts down after the idle
// timeout even if no shutdown request is sent.
func TestIdleTimeoutShutdown(t *testing.T) {
	lis := newTestListener()
	cachingAgent := CachingAgent{
		cache:         cache.NewMemCache(),
		lis:           lis,
		shutdownChan:  make(chan struct{}),
		idleTimeout:   50 * time.Millisecond,
		pruneInterval: -time.Microsecond, // disable pruning schedule for test
	}
	waitForServe := serveInBackground(t, &cachingAgent)
	waitForServe()
}

// TestConcurrentStoreConvergesOnNewerEntry verifies that concurrent stores of
// the same key converge: a response that was generated earlier (earlier
// expiry) never overwrites a newer one, regardless of arrival order.
func TestConcurrentStoreConvergesOnNewerEntry(t *testing.T) {
	cachingAgent, lis := setup()
	waitForServe := serveInBackground(t, &cachingAgent)

	older := api.CachableGetCredentialsResponse{
		CacheKey: "shared",
		Response: api.GetCredentialsResponse{
			Expires: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			Headers: map[string][]string{"x-generation": {"older"}},
		},
	}
	newer := api.CachableGetCredentialsResponse{
		CacheKey: "shared",
		Response: api.GetCredentialsResponse{
			Expires: time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339),
			Headers: map[string][]string{"x-generation": {"newer"}},
		},
	}

	var wg sync.WaitGroup
	// concurrent clients storing older and newer generations of the same key
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			entry := older
			if i%2 == 0 {
				entry = newer
			}
			payload, err := json.Marshal(entry)
			if err != nil {
				t.Errorf("marshaling store payload: %v", err)
				return
			}
			conn := lis.dial()
			defer conn.Close()
			if err := json.NewEncoder(conn).Encode(api.AgentRequest{Method: api.AgentRequestStore, Payload: payload}); err != nil {
				t.Errorf("sending store request: %v", err)
				return
			}
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			var resp api.AgentResponse
			if err := json.NewDecoder(conn).Decode(&resp); err != nil {
				t.Errorf("reading store response: %v", err)
				return
			}
			if resp.Status != api.AgentResponseOK {
				t.Errorf("unexpected store status: %q", resp.Status)
			}
		}(i)
	}
	// a concurrent prune must not lose any of the still-valid entries
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn := lis.dial()
			defer conn.Close()
			if err := json.NewEncoder(conn).Encode(api.AgentRequest{Method: api.AgentRequestPrune}); err != nil {
				t.Errorf("sending prune request: %v", err)
				return
			}
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			var resp api.AgentResponse
			if err := json.NewDecoder(conn).Decode(&resp); err != nil {
				t.Errorf("reading prune response: %v", err)
				return
			}
			if resp.Status != api.AgentResponseOK {
				t.Errorf("unexpected prune status: %q", resp.Status)
			}
		}()
	}
	wg.Wait()

	// the entry with the later expiry must have won
	conn := lis.dial()
	defer conn.Close()
	payload, err := json.Marshal("shared")
	mustNoErr(t, err)
	mustNoErr(t, json.NewEncoder(conn).Encode(api.AgentRequest{Method: api.AgentRequestRetrieve, Payload: payload}))
	mustNoErr(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	var resp api.AgentResponse
	mustNoErr(t, json.NewDecoder(conn).Decode(&resp))
	mustEqual(t, api.AgentResponseOK, resp.Status)
	var cached api.GetCredentialsResponse
	mustNoErr(t, json.Unmarshal(resp.Payload, &cached))
	if got := cached.Headers["x-generation"]; len(got) != 1 || got[0] != "newer" {
		t.Fatalf("expected the newer entry to win, got headers: %v", cached.Headers)
	}
	mustEqual(t, newer.Response.Expires, cached.Expires)

	cachingAgent.handleShutdown()
	waitForServe()
}

// TestAgentRestartReleasesSocketAndLock verifies that after shutdown and
// cleanup, the socket file and the lock file are released so that a new agent
// can start on the same paths.
func TestAgentRestartReleasesSocketAndLock(t *testing.T) {
	// keep the path short: unix socket paths are length-limited
	dir, err := os.MkdirTemp("", "ag")
	mustNoErr(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "a.sock")
	lockPath := filepath.Join(dir, "a.lock")

	runAgent := func() {
		agent, cleanup, err := NewCachingAgent(socketPath, lockPath, cache.NewMemCache(), -time.Microsecond, -time.Microsecond)
		mustNoErr(t, err)
		waitForServe := serveInBackground(t, agent)
		agent.handleShutdown()
		waitForServe()
		mustNoErr(t, cleanup())
	}

	runAgent()

	// the socket file must be gone after the agent stopped
	if _, err := os.Stat(socketPath); !os.IsNotExist(err) {
		t.Fatalf("socket file should be removed after shutdown, stat error: %v", err)
	}

	// a new agent must be able to bind the same socket and take the same lock
	runAgent()
}
