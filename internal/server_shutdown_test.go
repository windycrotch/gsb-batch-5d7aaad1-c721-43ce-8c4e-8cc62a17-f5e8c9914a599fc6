package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/arixbit/ginblade/config"
	"github.com/arixbit/ginblade/internal/bootstrap"
	"github.com/arixbit/ginblade/internal/errcode"
	"github.com/arixbit/ginblade/internal/service"
	"github.com/arixbit/ginblade/pkg/database"
	"github.com/arixbit/ginblade/pkg/response"
)

// The composition root wires the shared shutdown gate into the example service:
// while open, submissions reach the queue boundary (here the queue is not
// configured -> QUEUE_UNAVAILABLE); once the gate is closed by Server.Shutdown,
// new submissions are rejected with SERVICE_SHUTTING_DOWN before delivery.
func TestNewHTTPHandlersSubmitGateWiring(t *testing.T) {
	gin.SetMode(gin.TestMode)

	gate := service.NewSubmitGate()
	reg := &bootstrap.Registry{
		Cfg: &config.Config{},
		DB:  database.NewTestManager(nil),
	}
	handlers := newHTTPHandlers(reg, gate)
	if handlers.Example == nil {
		t.Fatal("expected example handler")
	}

	r := gin.New()
	r.POST("/api/v1/examples/tasks", handlers.Example.EnqueueTask)

	post := func(requestID string) response.Response {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/examples/tasks",
			strings.NewReader(`{"name":"wire","request_id":"`+requestID+`"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var env response.Response
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal response %q: %v", w.Body.String(), err)
		}
		return env
	}

	// Gate open, no queue configured in this registry -> not delivered.
	env := post("wire-open-1")
	if env.Code != errcode.QueueUnavailable.Code() {
		t.Fatalf("open gate: expected QUEUE_UNAVAILABLE(%d), got code %d", errcode.QueueUnavailable.Code(), env.Code)
	}

	// Simulate the shutdown sequence closing the shared gate.
	gate.Close()

	env = post("wire-closed-1")
	if env.Code != errcode.ServiceShuttingDown.Code() {
		t.Fatalf("closed gate: expected SERVICE_SHUTTING_DOWN(%d), got code %d (reason=%s)",
			errcode.ServiceShuttingDown.Code(), env.Code, env.Reason)
	}
}

// Server.Shutdown closes the submission gate before shutting the HTTP server,
// so the same gate instance shared with the service stops admitting deliveries.
func TestServerShutdownClosesSubmitGate(t *testing.T) {
	gate := service.NewSubmitGate()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	srv := &Server{HTTP: ts.Config, submitGate: gate}

	if !gate.Enter() {
		t.Fatal("fresh gate should admit submissions")
	}
	gate.Leave()

	shutdownCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Server.Shutdown: %v", err)
	}
	if gate.Enter() {
		t.Fatal("gate must reject new submissions after Server.Shutdown")
	}
}

// Server.Close also marks the gate closed for the force-close path.
func TestServerCloseClosesSubmitGate(t *testing.T) {
	gate := service.NewSubmitGate()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	srv := &Server{HTTP: ts.Config, submitGate: gate}
	if err := srv.Close(); err != nil {
		t.Fatalf("Server.Close: %v", err)
	}
	if gate.Enter() {
		t.Fatal("gate must reject after Server.Close")
	}
	ts.Close()
}
