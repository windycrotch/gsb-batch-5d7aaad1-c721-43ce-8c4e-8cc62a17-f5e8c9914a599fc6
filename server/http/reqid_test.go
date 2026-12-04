package http

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/efegreat/forgo/logger"

	"github.com/rs/zerolog"
)

// checkReqID fails the test unless the response's X-Request-ID header, the envelope's reqId and the
// operation log line's op_id all hold the same ID, and that ID is want when the client sent one.
func checkReqID(t *testing.T, w *httptest.ResponseRecorder, envelope, line map[string]any, want string) {
	t.Helper()
	header := w.Header().Get(ReqIDHeader)
	body, _ := envelope["reqId"].(string)
	logged, _ := line[logger.OperationIDLogKey].(string)
	if header == "" || body == "" || logged == "" {
		t.Fatalf("reqId missing somewhere: header %q, body %q, log %q", header, body, logged)
	}
	if header != body || body != logged {
		t.Fatalf("reqId mismatch: header %q, body %q, log %q", header, body, logged)
	}
	if want != "" && header != want {
		t.Fatalf("reqId %q, want the client's %q", header, want)
	}
}

// TestReqIDConsistentAcrossResponseAndLogs checks that one ID identifies a request in the response
// header, the response body and the request's log lines: the client's well-formed X-Request-ID when
// it sends one, and a server-generated one otherwise, including when the client's is malformed.
func TestReqIDConsistentAcrossResponseAndLogs(t *testing.T) {
	routes := append(testRoutes(), failingRoute("/charge", errDeclined))
	s := newLoggedServer(t, Config{Routes: routes})

	request := func(id, path string) (*httptest.ResponseRecorder, map[string]any) {
		r := httptest.NewRequest("GET", path, nil)
		if id != "" {
			r.Header.Set(ReqIDHeader, id)
		}
		s.logs.Reset()
		w := s.serve(r)
		var envelope map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("%s: response is not JSON: %q", path, w.Body.String())
		}
		return w, envelope
	}

	t.Run("success with the client's ID", func(t *testing.T) {
		w, envelope := request("client-req-1", "/health")
		if w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		checkReqID(t, w, envelope, s.logLines(t)["operation completed"], "client-req-1")
	})

	t.Run("success without an ID", func(t *testing.T) {
		w, envelope := request("", "/health")
		if w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		checkReqID(t, w, envelope, s.logLines(t)["operation completed"], "")
	})

	t.Run("malformed client ID is replaced", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/health", nil)
		r.Header.Set(ReqIDHeader, "bad id")
		s.logs.Reset()
		w := s.serve(r)
		var envelope map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("response is not JSON: %q", w.Body.String())
		}
		if w.Header().Get(ReqIDHeader) == "bad id" {
			t.Fatalf("malformed ID echoed in the response header: %q", w.Header().Get(ReqIDHeader))
		}
		checkReqID(t, w, envelope, s.logLines(t)["operation completed"], "")
	})

	t.Run("error with the client's ID", func(t *testing.T) {
		w, envelope := request("client-req-2", "/charge")
		if w.Code != http.StatusPreconditionFailed || envelope["errCode"] != "declined" {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		checkReqID(t, w, envelope, s.logLines(t)["operation failed"], "client-req-2")
	})

	t.Run("error without an ID", func(t *testing.T) {
		w, envelope := request("", "/nope")
		if w.Code != http.StatusNotFound || envelope["errCode"] != "route_not_found" {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		checkReqID(t, w, envelope, s.logLines(t)["operation failed"], "")
	})
}

// TestEncodeFailureReqID checks that a result that cannot be encoded is answered with the fallback
// error envelope, carrying the same ID as the response header and the log, while the log keeps the
// real failure instead of a success.
func TestEncodeFailureReqID(t *testing.T) {
	nan := HandlerAs[struct{}, float64](func() Handler[struct{}, float64] {
		return func(context.Context, struct{}) (float64, error) { return math.NaN(), nil }
	})
	s := newLoggedServer(t, Config{Routes: []RouteConfig{{Name: "nan", Method: "GET", Path: "/nan", Handler: nan}}})

	r := httptest.NewRequest("GET", "/nan", nil)
	r.Header.Set(ReqIDHeader, "encode-1")
	w := s.serve(r)

	var envelope map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("response is not JSON: %q", w.Body.String())
	}
	if w.Code != http.StatusInternalServerError || envelope["errCode"] != "internal" || envelope["errMsg"] != "an error occurred" {
		t.Fatalf("%d %s, want the fallback error envelope", w.Code, w.Body)
	}
	failed := s.logLines(t)["operation failed"]
	checkReqID(t, w, envelope, failed, "encode-1")
	if logged, _ := failed["error"].(string); !strings.Contains(logged, "unsupported value: NaN") {
		t.Fatalf("logged %q, want the encode failure", logged)
	}
	if _, ok := s.logLines(t)["operation completed"]; ok {
		t.Fatal("an encode failure logged as a success")
	}
}

// TestWrittenResponseKeepsStatusOnError checks that a handler that wrote its response keeps it when
// it then returns an error: no second body is written and the status is not overwritten, while the
// error is still logged with the request's ID.
func TestWrittenResponseKeepsStatusOnError(t *testing.T) {
	redirect := func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) }
	s := newLoggedServer(t, Config{Routes: []RouteConfig{writingRoute("/redirect", redirect, errDeclined)}})

	r := httptest.NewRequest("GET", "/redirect", nil)
	r.Header.Set(ReqIDHeader, "redirect-1")
	w := s.serve(r)

	if w.Code != http.StatusFound || w.Header().Get("Location") != "/elsewhere" {
		t.Fatalf("%d %v, want the handler's redirect", w.Code, w.Header())
	}
	if body := w.Body.String(); body != `<a href="/elsewhere">Found</a>.`+"\n\n" {
		t.Fatalf("body %q, want the redirect body alone", body)
	}
	failed := s.logLines(t)["operation failed"]
	if failed["err_code"] != "declined" || failed[logger.OperationIDLogKey] != "redirect-1" {
		t.Fatalf("logged %v, want the handler's error under the request's ID", failed)
	}
}

// TestConcurrentRequestsKeepTheirOwnIDs hammers one route with concurrent requests, each with its
// own X-Request-ID and payload, and checks that no response header, body or log line carries the ID
// or the result of another request. Run with -race to also catch data races.
func TestConcurrentRequestsKeepTheirOwnIDs(t *testing.T) {
	routes := append(testRoutes(), failingRoute("/charge", errDeclined))
	s := newTestServer(t, Config{Routes: routes})
	var logs lockedBuffer
	if err := s.Init(logger.NewCtx(context.Background(), zerolog.New(&logs))); err != nil {
		t.Fatal(err)
	}
	handler := s.Handler()

	const requests = 32
	var wg sync.WaitGroup
	for i := range requests {
		id := fmt.Sprintf("req-%03d", i)
		name := fmt.Sprintf("item-%03d", i)
		wg.Add(2)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			r := httptest.NewRequest("POST", "/v1/items", strings.NewReader(`{"name":"`+name+`"}`))
			r.Header.Set(ReqIDHeader, id)
			handler.ServeHTTP(w, r)

			if w.Code != http.StatusOK {
				t.Errorf("%s: %d %s", id, w.Code, w.Body)
				return
			}
			if header := w.Header().Get(ReqIDHeader); header != id {
				t.Errorf("%s: response header carries %q", id, header)
			}
			var envelope struct {
				ReqID  string `json:"reqId"`
				Result struct {
					Name string `json:"name"`
				} `json:"result"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
				t.Errorf("%s: response is not JSON: %q", id, w.Body.String())
				return
			}
			if envelope.ReqID != id || envelope.Result.Name != name {
				t.Errorf("%s: body carries reqId %q and name %q", id, envelope.ReqID, envelope.Result.Name)
			}
		}()
		go func() {
			defer wg.Done()
			errID := strings.Replace(id, "req-", "err-", 1)
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", "/charge", nil)
			r.Header.Set(ReqIDHeader, errID)
			handler.ServeHTTP(w, r)

			if w.Code != http.StatusPreconditionFailed {
				t.Errorf("%s: %d %s", errID, w.Code, w.Body)
				return
			}
			if header := w.Header().Get(ReqIDHeader); header != errID {
				t.Errorf("%s: response header carries %q", errID, header)
			}
			var envelope struct {
				ReqID   string `json:"reqId"`
				ErrCode string `json:"errCode"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
				t.Errorf("%s: response is not JSON: %q", errID, w.Body.String())
				return
			}
			if envelope.ReqID != errID || envelope.ErrCode != "declined" {
				t.Errorf("%s: body carries reqId %q and errCode %q", errID, envelope.ReqID, envelope.ErrCode)
			}
		}()
	}
	wg.Wait()

	completed, failed := 0, 0
	for line := range strings.Lines(logs.String()) {
		var fields map[string]any
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatalf("invalid log line %s: %v", line, err)
		}
		id, _ := fields[logger.OperationIDLogKey].(string)
		switch fields["message"] {
		case "operation completed":
			completed++
			if !strings.HasPrefix(id, "req-") {
				t.Errorf("completed line carries op_id %q", id)
			}
		case "operation failed":
			failed++
			if !strings.HasPrefix(id, "err-") {
				t.Errorf("failed line carries op_id %q", id)
			}
		}
	}
	if completed != requests || failed != requests {
		t.Fatalf("logged %d completed and %d failed, want %d of each", completed, failed, requests)
	}
}

// TestTerminateRejectsNewRequests checks that a request that arrives after Terminate started gets
// the unavailable error, while the requests already in flight finish and write their own responses.
func TestTerminateRejectsNewRequests(t *testing.T) {
	started, canceled, release := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
	s := newTestServer(t, Config{Addr: freeAddr(t), Routes: blockingRoutes(started, canceled, release)})
	served := startServer(t, s)

	type answer struct {
		status int
		body   string
	}
	inFlight := make(chan answer, 1)
	go func() {
		resp, err := testClient.Get("http://" + s.cfg.Addr + "/block")
		if err != nil {
			inFlight <- answer{}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			inFlight <- answer{}
			return
		}
		inFlight <- answer{resp.StatusCode, string(body)}
	}()
	<-started

	terminated := make(chan error, 1)
	go func() { terminated <- s.Terminate(context.Background()) }()
	select {
	case <-s.terminating:
	case <-time.After(5 * time.Second):
		t.Fatal("Terminate did not close State.Terminating")
	}

	// A request that arrives now, such as on a kept-alive connection the drain has not closed yet,
	// gets the unavailable error, whatever middlewares the server runs.
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/health", nil))
	var envelope map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("response is not JSON: %q", w.Body.String())
	}
	if w.Code != http.StatusServiceUnavailable || envelope["errCode"] != "terminating" {
		t.Fatalf("request during termination: %d %s, want 503 terminating", w.Code, w.Body)
	}
	if envelope["reqId"] == "" || w.Header().Get(ReqIDHeader) != envelope["reqId"] {
		t.Fatalf("terminating response without its ID: header %q, body %s", w.Header().Get(ReqIDHeader), w.Body)
	}

	// The request in flight still completes with its own response.
	close(release)
	if err := <-terminated; err != nil {
		t.Fatalf("terminate: %v", err)
	}
	if got := <-inFlight; got.status != http.StatusOK || !strings.Contains(got.body, `"reqId"`) {
		t.Fatalf("in-flight request answered %d %s, want its own 200 envelope", got.status, got.body)
	}
	waitServed(t, served)
}

// TestTerminateRejectsNewRequestsWithoutBaseMiddlewares checks the unavailable error also when the
// base middlewares are disabled, on a server that already terminated.
func TestTerminateRejectsNewRequestsWithoutBaseMiddlewares(t *testing.T) {
	for _, base := range []bool{true, false} {
		cfg := Config{Routes: testRoutes()}
		cfg.DisableBaseMiddlewares = !base
		s := newTestServer(t, cfg)
		if err := s.Terminate(context.Background()); err != nil {
			t.Fatal(err)
		}
		w, envelope := serve(t, s, "GET", "/health", "")
		if code, _ := envelope["errCode"].(string); w.Code != http.StatusServiceUnavailable || code != "terminating" {
			t.Errorf("base=%v after Terminate: %d %s, want 503 terminating", base, w.Code, w.Body)
		}
	}
}
