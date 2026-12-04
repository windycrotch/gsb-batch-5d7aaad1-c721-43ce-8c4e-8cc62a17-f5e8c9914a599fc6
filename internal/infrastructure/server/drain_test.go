package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/emoss08/gtc/internal/core/domain"
)

// mutableStalls is a StallReporter the test can change between requests, the
// way the CDC service records and clears stalls while it drains.
type mutableStalls struct {
	mu   sync.Mutex
	list []domain.SinkStall
}

func (m *mutableStalls) Stalls() []domain.SinkStall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.list
}

func (m *mutableStalls) set(list []domain.SinkStall) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.list = list
}

func newDrainTestServer(health *HealthStatus, stalls *mutableStalls) *Server {
	return New(ServerParams{
		Config:  Config{Port: 0},
		Checker: health,
		WAL:     fakeWAL{},
		Stalls:  stalls,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

func getJSON(t *testing.T, srv *Server, path string, out any) int {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.router.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
		t.Fatalf("GET %s: invalid JSON %q: %v", path, rec.Body.String(), err)
	}
	return rec.Code
}

// The moment shutdown starts, /readiness must flip to not_ready with a 503
// and keep naming the sinks still draining — even if the last health check
// (now stopped) left every sink looking healthy. The healthy sink must not
// be misjudged: only the draining one is listed.
func TestReadinessFlipsToNotReadyWhileDraining(t *testing.T) {
	health := NewHealthStatus()
	health.SetReady(true)
	health.UpdateSinkStatus(map[string]bool{"meilisearch": true, "redis-json": true})
	stalls := &mutableStalls{}
	srv := newDrainTestServer(health, stalls)

	var before readinessResponse
	if code := getJSON(t, srv, "/readiness", &before); code != http.StatusOK || before.Status != "ready" {
		t.Fatalf("must be ready before shutdown, got %d %+v", code, before)
	}

	// The shutdown signal arrives: the batch in flight is now waiting for
	// meilisearch inside the drain window.
	health.SetDraining(true)
	stalls.set([]domain.SinkStall{{
		Sink:     "meilisearch",
		Since:    time.Now().UTC(),
		Attempts: 4,
		Error:    "dial tcp: connection refused",
	}})

	var resp readinessResponse
	code := getJSON(t, srv, "/readiness", &resp)
	if code != http.StatusServiceUnavailable || resp.Status != "not_ready" {
		t.Fatalf("readiness must flip to not_ready at once, got %d %+v", code, resp)
	}
	if !resp.Draining {
		t.Errorf("readiness must report the drain, got %+v", resp)
	}
	if len(resp.StalledSinks) != 1 || resp.StalledSinks[0].Sink != "meilisearch" {
		t.Errorf("readiness must name the draining sink, got %+v", resp.StalledSinks)
	}
	if len(resp.UnhealthySinks) != 0 {
		t.Errorf("redis-json is healthy and must not be listed, got %v", resp.UnhealthySinks)
	}

	// A stale ready flag from the stopped health monitor must not win over
	// the drain: draining alone forces not_ready.
	health.SetReady(true)
	stalls.set(nil)
	var stale readinessResponse
	code = getJSON(t, srv, "/readiness", &stale)
	if code != http.StatusServiceUnavailable || stale.Status != "not_ready" || !stale.Draining {
		t.Errorf("draining must force not_ready even with a stale ready flag, got %d %+v", code, stale)
	}
}

// /api/stats must show the drain and the sinks still waiting, and must not
// keep a "stuck" record once the drain is over.
func TestStatsReflectsDrainAndClearsAfterwards(t *testing.T) {
	health := NewHealthStatus()
	health.SetReady(true)
	health.UpdateSinkStatus(map[string]bool{"meilisearch": true, "redis-json": true})
	stalls := &mutableStalls{}
	srv := newDrainTestServer(health, stalls)

	health.SetDraining(true)
	stalls.set([]domain.SinkStall{{
		Sink:     "meilisearch",
		Since:    time.Now().UTC(),
		Attempts: 2,
		Error:    "dial tcp: connection refused",
	}})

	var resp statsResponse
	getJSON(t, srv, "/api/stats", &resp)
	if !resp.Draining || resp.Ready {
		t.Errorf("stats must report the drain and not-ready, got draining=%v ready=%v",
			resp.Draining, resp.Ready)
	}
	sinkByName := map[string]sinkStats{}
	for _, st := range resp.Sinks {
		sinkByName[st.Name] = st
	}
	waiting, ok := sinkByName["meilisearch"]
	if !ok || waiting.Stalled == nil || waiting.Stalled.Attempts != 2 {
		t.Errorf("stats must show meilisearch waiting, got %+v", waiting)
	}
	if other, ok := sinkByName["redis-json"]; !ok || other.Stalled != nil || !other.Healthy {
		t.Errorf("redis-json must show healthy and not waiting, got %+v", other)
	}

	// The drain is over: the batch either completed or failed unconfirmed —
	// either way no stall record may be left behind.
	stalls.set(nil)
	var after statsResponse
	getJSON(t, srv, "/api/stats", &after)
	for _, st := range after.Sinks {
		if st.Stalled != nil {
			t.Errorf("stale stall for %q survived the drain: %+v", st.Name, *st.Stalled)
		}
	}
}
