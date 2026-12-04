package api

import (
	"bufio"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/leandronunes07/cnpj-rfb/pkg/config"
	"github.com/leandronunes07/cnpj-rfb/pkg/etl"
)

func newTestHandler(runFn func() error) (*APIHandler, *etl.RunManager) {
	manager := etl.NewRunManager(runFn)
	cfg := &config.Config{APIToken: "test-token"}
	return NewAPIHandler(cfg, nil, manager, nil, nil), manager
}

func doRequest(t *testing.T, fn http.HandlerFunc, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	fn(rec, req)
	return rec
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var body map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not JSON: %v (body: %s)", err, rec.Body.String())
	}
	return body
}

func TestTriggerETLAcceptedReturnsRun(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	handler, _ := newTestHandler(func() error { <-release; return nil })

	rec := doRequest(t, handler.HandleTriggerETL, http.MethodPost, "/api/v1/trigger-etl")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d (body: %s)", rec.Code, rec.Body.String())
	}

	body := decodeBody(t, rec)
	run, ok := body["run"].(map[string]interface{})
	if !ok {
		t.Fatalf("response must carry the accepted run, got %v", body)
	}
	if run["id"] == "" {
		t.Error("accepted run must have an id")
	}
	if run["status"] != string(etl.RunStatusQueued) && run["status"] != string(etl.RunStatusRunning) {
		t.Errorf("accepted run should be queued or already running, got %v", run["status"])
	}
}

func TestTriggerETLWhileRunningReturnsConflict(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	handler, _ := newTestHandler(func() error { <-release; return nil })

	first := doRequest(t, handler.HandleTriggerETL, http.MethodPost, "/api/v1/trigger-etl")
	if first.Code != http.StatusAccepted {
		t.Fatalf("first trigger: expected 202, got %d", first.Code)
	}

	// Clicking "check now" again (or a cron tick landing mid-run) must get
	// a distinguishable refusal that names the run already in progress —
	// not a second silent background execution.
	second := doRequest(t, handler.HandleTriggerETL, http.MethodPost, "/api/v1/trigger-etl")
	if second.Code != http.StatusConflict {
		t.Fatalf("duplicate trigger: expected 409, got %d (body: %s)", second.Code, second.Body.String())
	}

	body := decodeBody(t, second)
	if body["error"] == "" {
		t.Error("409 response must explain why the trigger was refused")
	}
	current, ok := body["current_run"].(map[string]interface{})
	if !ok || current["id"] == "" {
		t.Fatalf("409 response must identify the run in progress, got %v", body)
	}
	firstRun := decodeBody(t, first)["run"].(map[string]interface{})
	if current["id"] != firstRun["id"] {
		t.Errorf("current run %v should be the first trigger's run %v", current["id"], firstRun["id"])
	}
}

func TestTriggerETLDuringShutdownReturns503(t *testing.T) {
	handler, manager := newTestHandler(func() error { return nil })
	manager.BeginShutdown()

	rec := doRequest(t, handler.HandleTriggerETL, http.MethodPost, "/api/v1/trigger-etl")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 during shutdown, got %d", rec.Code)
	}
	if body := decodeBody(t, rec); body["error"] == "" {
		t.Error("503 response must explain the refusal")
	}
}

func TestRunEndpointsExposeLifecycle(t *testing.T) {
	handler, manager := newTestHandler(func() error {
		return errors.New("falha simulada")
	})

	triggered, err := manager.Trigger(etl.TriggerManual)
	if err != nil {
		t.Fatalf("trigger failed: %v", err)
	}
	if !manager.Wait(5 * time.Second) {
		t.Fatal("run did not finish")
	}

	// GET /api/v1/etl/runs — history with the finished run.
	rec := doRequest(t, handler.HandleListRuns, http.MethodGet, "/api/v1/etl/runs")
	if rec.Code != http.StatusOK {
		t.Fatalf("list runs: expected 200, got %d", rec.Code)
	}
	listBody := decodeBody(t, rec)
	runs, ok := listBody["runs"].([]interface{})
	if !ok || len(runs) != 1 {
		t.Fatalf("expected exactly 1 run in history, got %v", listBody)
	}
	run := runs[0].(map[string]interface{})
	if run["id"] != triggered.ID {
		t.Errorf("listed run id %v != triggered %v", run["id"], triggered.ID)
	}
	if run["status"] != string(etl.RunStatusFailed) {
		t.Errorf("expected failed status, got %v", run["status"])
	}
	if run["error"] != "falha simulada" {
		t.Errorf("error not preserved, got %v", run["error"])
	}
	if run["finished_at"] == nil {
		t.Error("finished run must expose its end time")
	}

	// GET /api/v1/etl/runs/{id} — single run lookup.
	rec = doRequest(t, handler.HandleGetRun, http.MethodGet, "/api/v1/etl/runs/"+triggered.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("get run: expected 200, got %d", rec.Code)
	}
	if got := decodeBody(t, rec); got["id"] != triggered.ID {
		t.Errorf("get run returned %v, want id %v", got, triggered.ID)
	}

	// Unknown id → 404.
	rec = doRequest(t, handler.HandleGetRun, http.MethodGet, "/api/v1/etl/runs/run-inexistente")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown run: expected 404, got %d", rec.Code)
	}

	// "current" with nothing active → 200 with null run (what the
	// dashboard polls; a restart must never report a stale running run).
	rec = doRequest(t, handler.HandleGetRun, http.MethodGet, "/api/v1/etl/runs/current")
	if rec.Code != http.StatusOK {
		t.Fatalf("current run: expected 200, got %d", rec.Code)
	}
	if got := decodeBody(t, rec); got["run"] != nil {
		t.Errorf("expected null current run while idle, got %v", got["run"])
	}
}

// TestSSEStreamClosesOnBroadcasterClose verifies the dashboard's live-log
// connection ends when the server shuts down, instead of hanging until the
// process exits.
func TestSSEStreamClosesOnBroadcasterClose(t *testing.T) {
	broadcaster := &SSEBroadcaster{clients: make(map[chan string]bool)}
	server := httptest.NewServer(broadcaster)
	defer server.Close()

	resp, err := http.Get(server.URL)
	if err != nil {
		t.Fatalf("connecting SSE: %v", err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("expected event-stream, got %q", ct)
	}

	broadcaster.Broadcast("linha de log ao vivo")

	lines := make(chan string, 1)
	errs := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			if strings.HasPrefix(scanner.Text(), "data: ") {
				lines <- scanner.Text()
			}
		}
		// Scanner returning means the stream ended (server closed it).
		errs <- scanner.Err()
	}()

	select {
	case line := <-lines:
		if line != "data: linha de log ao vivo" {
			t.Fatalf("unexpected SSE line %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not receive broadcast line")
	}

	broadcaster.Close()

	select {
	case err := <-errs:
		if err != nil {
			t.Fatalf("stream should end cleanly on shutdown, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SSE stream did not close after broadcaster shutdown")
	}

	// New connections during shutdown are refused, not left hanging.
	resp2, err := http.Get(server.URL)
	if err != nil {
		t.Fatalf("connecting SSE after close: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for SSE after shutdown, got %d", resp2.StatusCode)
	}
}
