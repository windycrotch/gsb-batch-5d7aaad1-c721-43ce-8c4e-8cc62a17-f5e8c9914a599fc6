package docker

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	dockerclient "github.com/docker/docker/client"
)

// fakeEngine is a minimal Docker Engine API served by httptest. Handlers are
// keyed by "METHOD /path" with the /v1.xx prefix stripped; unknown routes get
// a 404 (which the client maps to errdefs.NotFound). Every request is
// recorded as "METHOD /path?rawquery".
type fakeEngine struct {
	t        *testing.T
	mu       sync.Mutex
	reqs     []string
	handlers map[string]http.HandlerFunc
	srv      *httptest.Server
}

var apiVersionPrefix = regexp.MustCompile(`^/v[0-9.]+`)

// newFakeEngine starts a fake engine and a Docker adapter pointed at it.
func newFakeEngine(t *testing.T) (*fakeEngine, *Docker) {
	t.Helper()
	// FromEnv runs first in NewDocker; keep a developer's env out of the test.
	for _, k := range []string{"DOCKER_HOST", "DOCKER_API_VERSION", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY"} {
		t.Setenv(k, "")
	}
	e := &fakeEngine{t: t, handlers: map[string]http.HandlerFunc{}}
	e.srv = httptest.NewServer(http.HandlerFunc(e.serve))
	t.Cleanup(e.srv.Close)
	d, err := NewDocker(dockerclient.WithHost("tcp://"+e.srv.Listener.Addr().String()), dockerclient.WithVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.c.Close() })
	return e, d
}

func (e *fakeEngine) serve(w http.ResponseWriter, r *http.Request) {
	p := apiVersionPrefix.ReplaceAllString(r.URL.Path, "")
	rec := r.Method + " " + p
	if r.URL.RawQuery != "" {
		rec += "?" + r.URL.RawQuery
	}
	e.mu.Lock()
	e.reqs = append(e.reqs, rec)
	h := e.handlers[r.Method+" "+p]
	e.mu.Unlock()
	if h == nil {
		writeErr(w, http.StatusNotFound, "no such object: "+p)
		return
	}
	h(w, r)
}

// on registers a handler for "METHOD /path".
func (e *fakeEngine) on(route string, h http.HandlerFunc) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.handlers[route] = h
}

// onJSON registers a handler answering v as JSON with status 200.
func (e *fakeEngine) onJSON(route string, v any) {
	e.on(route, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, v) })
}

// onErr registers a handler failing with status code.
func (e *fakeEngine) onErr(route string, code int) {
	e.on(route, func(w http.ResponseWriter, _ *http.Request) { writeErr(w, code, "boom") })
}

// requests returns the recorded requests.
func (e *fakeEngine) requests() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.reqs...)
}

// called reports whether a request starting with prefix ("METHOD /path") was made.
func (e *fakeEngine) called(prefix string) bool {
	for _, r := range e.requests() {
		if r == prefix || strings.HasPrefix(r, prefix+"?") {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"message": msg})
}
