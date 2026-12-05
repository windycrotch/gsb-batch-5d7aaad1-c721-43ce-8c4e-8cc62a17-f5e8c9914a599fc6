package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/openchami/magellan/internal/server"
	_ "github.com/openchami/magellan/pkg/bmc/vendors"
	"github.com/openchami/magellan/pkg/secrets"
	"github.com/openchami/magellan/pkg/service"
	"github.com/openchami/magellan/pkg/test"
	"github.com/stmcginnis/gofish/schemas"
)

// countingRedfish is a stateful Redfish stub that counts the Reset actions it
// actually receives — the ground truth for "the BMC was only told once". It
// can optionally block the Reset handler until release is closed, to exercise
// in-flight request merging, and can freeze power-state updates to exercise
// confirmation timeouts.
type countingRedfish struct {
	t *testing.T

	mu          sync.Mutex
	state       schemas.PowerState
	resetCount  atomic.Int64
	enterCount  atomic.Int64
	resetTypes  []schemas.ResetType
	block       chan struct{} // non-nil: Reset handler blocks until closed
	freezeState bool          // true: Reset does not mutate PowerState
	resetBodies []string
}

func newCountingRedfish(t *testing.T, initial schemas.PowerState) *countingRedfish {
	t.Helper()
	c := &countingRedfish{
		t:     t,
		state: initial,
		resetTypes: []schemas.ResetType{
			schemas.OnResetType, schemas.ForceOffResetType,
			schemas.GracefulShutdownResetType, schemas.ForceRestartResetType,
			schemas.GracefulRestartResetType, schemas.PowerCycleResetType,
			schemas.ForceOnResetType,
		},
	}
	return c
}

func (c *countingRedfish) start() *httptest.Server {
	mux := chi.NewMux()
	mux.HandleFunc("/redfish/v1/", test.Make(test.RESPONSE_ServiceRoot))
	mux.HandleFunc("/redfish/v1", test.Make(test.RESPONSE_ServiceRoot))
	mux.HandleFunc("/redfish/v1/Systems", test.Make(test.RESPONSE_Systems))
	mux.HandleFunc("/redfish/v1/Managers", test.Make(test.RESPONSE_Managers))
	mux.HandleFunc("/redfish/v1/Managers/bmc", test.Make(test.RESPONSE_Manager))
	mux.HandleFunc("/redfish/v1/Managers/bmc/EthernetInterfaces", test.Make(test.RESPONSE_EthernetInterfaceCollection))
	mux.HandleFunc("/redfish/v1/Managers/bmc/EthernetInterfaces/1", test.Make(test.RESPONSE_ManagerEthernetInterface))
	mux.HandleFunc("/redfish/v1/Systems/Node0", func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		s := c.state
		c.mu.Unlock()
		_, _ = w.Write([]byte(c.systemJSON(s)))
	})
	mux.HandleFunc("/redfish/v1/Systems/Node0/Actions/ComputerSystem.Reset", func(w http.ResponseWriter, r *http.Request) {
		var b struct{ ResetType string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		c.enterCount.Add(1)
		if c.block != nil {
			<-c.block
		}
		c.resetCount.Add(1)
		c.mu.Lock()
		c.resetBodies = append(c.resetBodies, b.ResetType)
		if !c.freezeState {
			switch schemas.ResetType(b.ResetType) {
			case schemas.OnResetType, schemas.ForceOnResetType:
				c.state = schemas.OnPowerState
			case schemas.ForceOffResetType, schemas.GracefulShutdownResetType:
				c.state = schemas.OffPowerState
			}
		}
		c.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewTLSServer(mux)
	c.t.Cleanup(srv.Close)
	return srv
}

func (c *countingRedfish) systemJSON(state schemas.PowerState) string {
	allowed := ""
	for i, rt := range c.resetTypes {
		if i > 0 {
			allowed += ","
		}
		allowed += fmt.Sprintf("%q", rt)
	}
	return fmt.Sprintf(`{
		"@odata.id": "/redfish/v1/Systems/Node0",
		"@odata.type": "#ComputerSystem.v1_5_0.ComputerSystem",
		"Id": "Node0", "Name": "Node0", "PowerState": "%s",
		"Actions": { "#ComputerSystem.Reset": {
			"ResetType@Redfish.AllowableValues": [%s],
			"target": "/redfish/v1/Systems/Node0/Actions/ComputerSystem.Reset"
		}}
	}`, state, allowed)
}

func (c *countingRedfish) count() int64 { return c.resetCount.Load() }

func (c *countingRedfish) entered() int64 { return c.enterCount.Load() }

// newIdempotencyHandler builds a server handler backed by a fresh service and
// an idempotency store in dir (empty path keeps the store in memory).
func newIdempotencyHandler(t *testing.T, storePath string) (*server.Server, http.Handler, *service.Service) {
	t.Helper()
	svc := service.New(secrets.NewStaticStore("test", "test"))
	svc.Insecure = true
	t.Cleanup(svc.Close)
	srv := server.New(svc, server.Config{IdempotencyStorePath: storePath})
	t.Cleanup(func() { _ = srv.Close() })
	return srv, srv.Handler(), svc
}

func powerBody(mockURL, key string, extra map[string]any) map[string]any {
	body := map[string]any{"bmc": mockURL, "system": "Node0"}
	if key != "" {
		body["idempotencyKey"] = key
	}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

func TestIdempotentReplayIssuesSingleReset(t *testing.T) {
	mock := newCountingRedfish(t, schemas.OffPowerState)
	mockURL := mock.start().URL
	_, h, _ := newIdempotencyHandler(t, filepath.Join(t.TempDir(), "idem.db"))

	first := do(t, h, http.MethodPost, "/v1/power",
		powerBody(mockURL, "dup-key", map[string]any{"operation": "on"}), nil)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status = %d, want 202; body=%s", first.Code, first.Body.String())
	}
	if first.Header().Get("Idempotency-Key") != "dup-key" {
		t.Fatalf("missing Idempotency-Key header: %v", first.Header())
	}

	// Three retries, same key: all must return the first result and never
	// generate another Reset.
	for i := 0; i < 3; i++ {
		rec := do(t, h, http.MethodPost, "/v1/power",
			powerBody(mockURL, "dup-key", map[string]any{"operation": "on"}), nil)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("retry %d status = %d, want 202; body=%s", i, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Idempotency-Replay") != "true" {
			t.Fatalf("retry %d missing Idempotency-Replay header", i)
		}
		if rec.Body.String() != first.Body.String() {
			t.Fatalf("retry %d body = %s, want identical %s", i, rec.Body.String(), first.Body.String())
		}
	}
	if got := mock.count(); got != 1 {
		t.Fatalf("BMC received %d Reset actions, want exactly 1", got)
	}
}

func TestIdempotencyConflictRejected(t *testing.T) {
	mock := newCountingRedfish(t, schemas.OffPowerState)
	mockURL := mock.start().URL
	_, h, _ := newIdempotencyHandler(t, filepath.Join(t.TempDir(), "idem.db"))

	first := do(t, h, http.MethodPost, "/v1/power",
		powerBody(mockURL, "shared-key", map[string]any{"operation": "on"}), nil)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status = %d body=%s", first.Code, first.Body.String())
	}

	// Same key, different action.
	conflict := do(t, h, http.MethodPost, "/v1/power",
		powerBody(mockURL, "shared-key", map[string]any{"operation": "off"}), nil)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409; body=%s", conflict.Code, conflict.Body.String())
	}
	errBody := decodeBody(t, conflict)
	if errBody["error"] == "" || errBody["error"] == nil {
		t.Fatalf("conflict must explain the mismatch, got %s", conflict.Body.String())
	}

	// Same key, different system.
	conflict2 := do(t, h, http.MethodPost, "/v1/power",
		map[string]any{"bmc": mockURL, "system": "Node1", "operation": "on", "idempotencyKey": "shared-key"}, nil)
	if conflict2.Code != http.StatusConflict {
		t.Fatalf("system conflict status = %d, want 409", conflict2.Code)
	}

	// The conflict must not have produced any additional BMC action.
	if got := mock.count(); got != 1 {
		t.Fatalf("BMC received %d Reset actions, want 1", got)
	}
}

func TestInFlightSameKeyMerges(t *testing.T) {
	mock := newCountingRedfish(t, schemas.OffPowerState)
	mock.block = make(chan struct{}) // Reset blocks until the test releases it
	mockURL := mock.start().URL
	_, h, _ := newIdempotencyHandler(t, filepath.Join(t.TempDir(), "idem.db"))

	leaderDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		leaderDone <- do(t, h, http.MethodPost, "/v1/power",
			powerBody(mockURL, "merge-key", map[string]any{"operation": "on"}), nil)
	}()

	// Wait until the leader's BMC action is actually in flight at the stub.
	deadline := time.Now().Add(5 * time.Second)
	for mock.entered() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if mock.entered() != 1 {
		t.Fatalf("leader Reset not observed, entered=%d", mock.entered())
	}

	// Five concurrent followers with the same key must all park, not issue.
	var wg sync.WaitGroup
	results := make([]*httptest.ResponseRecorder, 5)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = do(t, h, http.MethodPost, "/v1/power",
				powerBody(mockURL, "merge-key", map[string]any{"operation": "on"}), nil)
		}(i)
	}

	// Give followers time to (incorrectly) hit the stub; the entry count must
	// stay at 1 while the leader holds the block.
	time.Sleep(200 * time.Millisecond)
	if got := mock.entered(); got != 1 {
		t.Fatalf("%d requests reached the BMC while leader was in flight, want 1", got)
	}

	close(mock.block)

	leader := <-leaderDone
	if leader.Code != http.StatusAccepted {
		t.Fatalf("leader status = %d body=%s", leader.Code, leader.Body.String())
	}
	wg.Wait()
	for i, rec := range results {
		if rec.Code != http.StatusAccepted {
			t.Fatalf("follower %d status = %d, want 202; body=%s", i, rec.Code, rec.Body.String())
		}
		if rec.Body.String() != leader.Body.String() {
			t.Fatalf("follower %d body = %s, want leader body %s", i, rec.Body.String(), leader.Body.String())
		}
		if rec.Header().Get("Idempotency-Replay") != "true" {
			t.Fatalf("follower %d missing replay header", i)
		}
	}
	if got := mock.count(); got != 1 {
		t.Fatalf("BMC received %d Reset actions total, want exactly 1", got)
	}
}

func TestIdempotentWaitConfirmedReplay(t *testing.T) {
	mock := newCountingRedfish(t, schemas.OffPowerState)
	mockURL := mock.start().URL
	_, h, _ := newIdempotencyHandler(t, filepath.Join(t.TempDir(), "idem.db"))

	first := do(t, h, http.MethodPost, "/v1/power",
		powerBody(mockURL, "wait-key", map[string]any{"operation": "on", "wait": true}), nil)
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200 confirmed; body=%s", first.Code, first.Body.String())
	}
	body := decodeBody(t, first)
	if body["status"] != "confirmed" || body["finalState"] != string(schemas.OnPowerState) {
		t.Fatalf("unexpected confirmed body: %v", body)
	}

	retry := do(t, h, http.MethodPost, "/v1/power",
		powerBody(mockURL, "wait-key", map[string]any{"operation": "on", "wait": true}), nil)
	if retry.Code != http.StatusOK || retry.Body.String() != first.Body.String() {
		t.Fatalf("retry = %d %s, want identical 200 body", retry.Code, retry.Body.String())
	}
	if got := mock.count(); got != 1 {
		t.Fatalf("BMC received %d Reset actions, want 1", got)
	}
}

func TestIdempotentUnconfirmableIsHonest(t *testing.T) {
	// A restart has no stable target power state: the action is issued but the
	// outcome is unconfirmable. Callers must see 202 + explicit status, and a
	// retry must replay it instead of reissuing or pretending success.
	mock := newCountingRedfish(t, schemas.OnPowerState)
	mockURL := mock.start().URL
	_, h, _ := newIdempotencyHandler(t, filepath.Join(t.TempDir(), "idem.db"))

	first := do(t, h, http.MethodPost, "/v1/power",
		powerBody(mockURL, "restart-key", map[string]any{"operation": "soft-restart", "wait": true}), nil)
	if first.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (issued, unconfirmed); body=%s", first.Code, first.Body.String())
	}
	if got := decodeBody(t, first)["status"]; got != string("unconfirmable") {
		t.Fatalf("status field = %v, want unconfirmable", got)
	}

	retry := do(t, h, http.MethodPost, "/v1/power",
		powerBody(mockURL, "restart-key", map[string]any{"operation": "soft-restart", "wait": true}), nil)
	if retry.Code != http.StatusAccepted || retry.Body.String() != first.Body.String() {
		t.Fatalf("retry = %d %s, want identical unconfirmed response", retry.Code, retry.Body.String())
	}
	if got := mock.count(); got != 1 {
		t.Fatalf("BMC received %d Reset actions, want 1", got)
	}
}

func TestIdempotentTimedOutReportsIssuedNotConfirmed(t *testing.T) {
	// Stub freezes state: the reset is issued but "on" can never confirm within
	// the 1s deadline. The response must be 202 timed-out, and a replay must not
	// issue a second reset.
	mock := newCountingRedfish(t, schemas.OffPowerState)
	mock.freezeState = true
	mockURL := mock.start().URL
	_, h, _ := newIdempotencyHandler(t, filepath.Join(t.TempDir(), "idem.db"))

	first := do(t, h, http.MethodPost, "/v1/power",
		powerBody(mockURL, "timeout-key", map[string]any{
			"operation": "on", "wait": true, "timeoutSeconds": 1,
		}), nil)
	if first.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", first.Code, first.Body.String())
	}
	if got := decodeBody(t, first)["status"]; got != string("timed-out") {
		t.Fatalf("status field = %v, want timed-out", got)
	}
	if got := mock.count(); got != 1 {
		t.Fatalf("BMC received %d Reset actions, want 1", got)
	}

	retry := do(t, h, http.MethodPost, "/v1/power",
		powerBody(mockURL, "timeout-key", map[string]any{
			"operation": "on", "wait": true, "timeoutSeconds": 1,
		}), nil)
	if retry.Code != http.StatusAccepted || retry.Body.String() != first.Body.String() {
		t.Fatalf("retry = %d %s, want identical timed-out response", retry.Code, retry.Body.String())
	}
	if got := mock.count(); got != 1 {
		t.Fatalf("BMC received %d Reset actions after replay, want still 1", got)
	}
}

func TestDistinctKeysAreIndependent(t *testing.T) {
	mock := newCountingRedfish(t, schemas.OffPowerState)
	mockURL := mock.start().URL
	_, h, _ := newIdempotencyHandler(t, filepath.Join(t.TempDir(), "idem.db"))

	for _, key := range []string{"key-a", "key-b"} {
		rec := do(t, h, http.MethodPost, "/v1/power",
			powerBody(mockURL, key, map[string]any{"operation": "on"}), nil)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("key %s status = %d body=%s", key, rec.Code, rec.Body.String())
		}
	}
	if got := mock.count(); got != 2 {
		t.Fatalf("BMC received %d Reset actions for two distinct keys, want 2", got)
	}
}

func TestDrainRejectsNewWritesButKeepsReadsAndReplays(t *testing.T) {
	mock := newCountingRedfish(t, schemas.OffPowerState)
	mockURL := mock.start().URL
	srv, h, svc := newIdempotencyHandler(t, filepath.Join(t.TempDir(), "idem.db"))

	// Complete one keyed request before the drain.
	done := do(t, h, http.MethodPost, "/v1/power",
		powerBody(mockURL, "before-drain", map[string]any{"operation": "on"}), nil)
	if done.Code != http.StatusAccepted {
		t.Fatalf("pre-drain request failed: %s", done.Body.String())
	}

	srv.IdempotencyStore().BeginDrain()

	// New power writes are refused, including keyless ones.
	newReq := do(t, h, http.MethodPost, "/v1/power",
		powerBody(mockURL, "after-drain", map[string]any{"operation": "on"}), nil)
	if newReq.Code != http.StatusServiceUnavailable {
		t.Fatalf("new write during drain = %d, want 503; body=%s", newReq.Code, newReq.Body.String())
	}
	keylessReq := do(t, h, http.MethodPost, "/v1/power",
		powerBody(mockURL, "", map[string]any{"operation": "on"}), nil)
	if keylessReq.Code != http.StatusServiceUnavailable {
		t.Fatalf("keyless write during drain = %d, want 503; body=%s", keylessReq.Code, keylessReq.Body.String())
	}

	// Replays of a known completed key still work and do not hit the BMC again.
	replay := do(t, h, http.MethodPost, "/v1/power",
		powerBody(mockURL, "before-drain", map[string]any{"operation": "on"}), nil)
	if replay.Code != http.StatusAccepted || replay.Body.String() != done.Body.String() {
		t.Fatalf("replay during drain = %d %s, want identical 202", replay.Code, replay.Body.String())
	}

	// Health and read-only endpoints are unaffected by the drain gate.
	if rec := do(t, h, http.MethodGet, "/healthz", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("/healthz during drain = %d, want 200", rec.Code)
	}
	if rec := do(t, h, http.MethodGet, "/readyz", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("/readyz during drain = %d, want 200", rec.Code)
	}
	// Cached gofish sessions are bound to the context of the request that
	// opened them and middleware.Timeout cancels it on completion; drop the
	// cache so each read gets a fresh, request-scoped session.
	svc.Manager.LogoutAll()
	if rec := do(t, h, http.MethodGet, powerQuery("/v1/power", mockURL, "Node0"), nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/power during drain = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	svc.Manager.LogoutAll()
	if rec := do(t, h, http.MethodGet, powerQuery("/v1/power/reset-types", mockURL, "Node0"), nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("reset-types during drain = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	if got := mock.count(); got != 1 {
		t.Fatalf("BMC received %d Reset actions, want 1 (the pre-drain one)", got)
	}
}

func TestIdempotencyRecordSurvivesServerRestart(t *testing.T) {
	mock := newCountingRedfish(t, schemas.OffPowerState)
	mockURL := mock.start().URL
	dbPath := filepath.Join(t.TempDir(), "idem.db")

	_, h1, _ := newIdempotencyHandler(t, dbPath)
	first := do(t, h1, http.MethodPost, "/v1/power",
		powerBody(mockURL, "restart-persist", map[string]any{"operation": "on"}), nil)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status = %d body=%s", first.Code, first.Body.String())
	}
	if got := mock.count(); got != 1 {
		t.Fatalf("pre-restart reset count = %d, want 1", got)
	}

	// Rebuild the daemon against the same database, mimicking a process restart.
	svc2 := service.New(secrets.NewStaticStore("test", "test"))
	svc2.Insecure = true
	srv2 := server.New(svc2, server.Config{IdempotencyStorePath: dbPath})
	defer func() {
		_ = srv2.Close()
		svc2.Close()
	}()
	h2 := srv2.Handler()

	retry := do(t, h2, http.MethodPost, "/v1/power",
		powerBody(mockURL, "restart-persist", map[string]any{"operation": "on"}), nil)
	if retry.Code != http.StatusAccepted || retry.Body.String() != first.Body.String() {
		t.Fatalf("post-restart retry = %d %s, want identical stored response", retry.Code, retry.Body.String())
	}
	if got := mock.count(); got != 1 {
		t.Fatalf("BMC received %d Reset actions after daemon restart, want still 1", got)
	}

	// Same key, different action remains a conflict after restart.
	conflict := do(t, h2, http.MethodPost, "/v1/power",
		powerBody(mockURL, "restart-persist", map[string]any{"operation": "off"}), nil)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("post-restart conflict = %d, want 409", conflict.Code)
	}
}

func TestKeylessRequestBypassesIdempotency(t *testing.T) {
	// Backward compatibility: without an idempotency key every request executes
	// directly, exactly as before the feature existed.
	mock := newCountingRedfish(t, schemas.OffPowerState)
	mockURL := mock.start().URL
	_, h, _ := newIdempotencyHandler(t, filepath.Join(t.TempDir(), "idem.db"))

	for i := 0; i < 2; i++ {
		rec := do(t, h, http.MethodPost, "/v1/power",
			powerBody(mockURL, "", map[string]any{"operation": "on"}), nil)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("keyless request %d = %d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	if got := mock.count(); got != 2 {
		t.Fatalf("keyless requests produced %d resets, want 2 (no deduplication without a key)", got)
	}
}
