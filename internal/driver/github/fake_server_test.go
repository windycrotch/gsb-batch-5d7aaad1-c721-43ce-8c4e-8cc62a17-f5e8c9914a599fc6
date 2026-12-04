package github

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/bigbadbyte/runbox/internal/ci"
)

// fakeGitHub fakes the GitHub REST API (registration token, app access
// token, runner registration) and the Actions service endpoints the scaleset
// client uses. The GitHub config URL is <srv>/<org>; since the host is not
// github.com, the client talks to <srv>/api/v3 for the REST API, and the
// runner-registration response points the Actions service at <srv>/tenant.
type fakeGitHub struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	requests []string // "METHOD /path" (tenant prefix stripped)
	nextID   int
	sets     map[int]*scaleset.RunnerScaleSet
	groups   map[string]int
	acquired [][]int64
	sessions int // currently open sessions

	// Behaviour knobs (set before use).
	fail          map[string]int // "METHOD /path" -> status code to reply with
	dropLabels    []string       // labels the read-back silently drops
	jitNoRunner   bool
	conflicts     int // session creates that answer 409 before succeeding
	sessionStats  scaleset.RunnerScaleSetStatistic
	messages      []string // queued message bodies (JSON) for the queue
	revokeMissing bool     // agent DELETE answers 404 AgentNotFoundException
	done          chan struct{}
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{t: t, nextID: 100, sets: map[int]*scaleset.RunnerScaleSet{}, groups: map[string]int{"ci": 7},
		fail: map[string]int{}, done: make(chan struct{})}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(func() {
		close(f.done)
		f.srv.Close()
	})
	// Inject the test server's client and disable retries (fast failures).
	old, oldDelay := clientOptions, sessionRetryDelay
	clientOptions = []scaleset.HTTPOption{
		scaleset.WithHTTPClient(f.srv.Client()),
		scaleset.WithRetry(scaleset.RetryConfig{Max: 0, WaitMin: time.Millisecond, WaitMax: time.Millisecond}),
		scaleset.WithLogger(slog.New(slog.DiscardHandler)),
	}
	sessionRetryDelay = 5 * time.Millisecond
	t.Cleanup(func() { clientOptions, sessionRetryDelay = old, oldDelay })
	return f
}

func (f *fakeGitHub) url() string { return f.srv.URL + "/myorg" }

func (f *fakeGitHub) spec() ci.PoolSpec {
	return ci.PoolSpec{Profile: "p1", Name: "bbb", Labels: []string{"self-hosted", "bbb-ci"}, MaxRunners: 3,
		URL: f.url(), Credentials: ci.Credentials{Token: "pat"}, Version: "test"}
}

// addSet registers an existing scale set and returns it.
func (f *fakeGitHub) addSet(name string, group int, labels []string, st *scaleset.RunnerScaleSetStatistic) *scaleset.RunnerScaleSet {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	s := &scaleset.RunnerScaleSet{ID: f.nextID, Name: name, RunnerGroupID: group, Statistics: st}
	for _, l := range labels {
		s.Labels = append(s.Labels, scaleset.Label{Name: l, Type: "System"})
	}
	f.sets[s.ID] = s
	return s
}

// do runs fn with the fake's state locked (knobs are read by server goroutines).
func (f *fakeGitHub) do(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

// hasSet reports whether scale set id exists.
func (f *fakeGitHub) hasSet(id int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.sets[id]
	return ok
}

func (f *fakeGitHub) reqs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *fakeGitHub) count(prefix string) int {
	n := 0
	for _, r := range f.reqs() {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

// adminToken is an (unsigned) JWT the client only parses for its expiry.
func adminToken() string {
	enc := base64.RawURLEncoding.EncodeToString
	exp := time.Now().Add(time.Hour).Unix()
	return enc([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc([]byte(fmt.Sprintf(`{"exp":%d}`, exp))) + "." + enc([]byte("sig"))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

const setsPath = "/_apis/runtime/runnerscalesets"

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/tenant")
	key := r.Method + " " + path
	f.mu.Lock()
	f.requests = append(f.requests, key)
	code, failing := f.fail[key]
	f.mu.Unlock()
	if failing {
		writeJSON(w, code, map[string]string{"typeName": "FakeException", "message": "injected failure"})
		return
	}
	switch {
	case path == "/api/v3/orgs/myorg/actions/runners/registration-token":
		writeJSON(w, http.StatusCreated, map[string]string{"token": "reg-token"})
	case strings.HasPrefix(path, "/api/v3/app/installations/"):
		writeJSON(w, http.StatusCreated, map[string]string{"token": "inst-token"})
	case path == "/api/v3/actions/runner-registration":
		writeJSON(w, http.StatusOK, map[string]string{"url": f.srv.URL + "/tenant/", "token": adminToken()})
	case path == "/_apis/runtime/runnergroups/":
		f.serveGroups(w, r)
	case path == setsPath && r.Method == http.MethodGet:
		f.serveListSets(w, r)
	case path == setsPath && r.Method == http.MethodPost:
		f.serveCreateSet(w, r)
	case strings.HasPrefix(path, setsPath+"/"):
		f.serveSet(w, r, strings.Split(strings.TrimPrefix(path, setsPath+"/"), "/"))
	case strings.HasPrefix(path, "/_apis/distributedtask/pools/0/agents/") && r.Method == http.MethodDelete:
		f.mu.Lock()
		missing := f.revokeMissing
		f.mu.Unlock()
		if missing {
			writeJSON(w, http.StatusNotFound, map[string]string{"typeName": "AgentNotFoundException", "message": "gone"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case path == "/queue" && r.Method == http.MethodGet:
		f.serveQueue(w, r)
	case strings.HasPrefix(path, "/queue/") && r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func (f *fakeGitHub) serveGroups(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("groupName")
	f.mu.Lock()
	id, ok := f.groups[name]
	f.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusOK, scaleset.RunnerGroupList{})
		return
	}
	writeJSON(w, http.StatusOK, scaleset.RunnerGroupList{Count: 1, RunnerGroups: []scaleset.RunnerGroup{{ID: id, Name: name}}})
}

func (f *fakeGitHub) serveListSets(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	gid, _ := strconv.Atoi(r.URL.Query().Get("runnerGroupId"))
	f.mu.Lock()
	var found []scaleset.RunnerScaleSet
	for _, s := range f.sets {
		if s.Name == name && s.RunnerGroupID == gid {
			found = append(found, *s)
		}
	}
	f.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"count": len(found), "value": found})
}

func (f *fakeGitHub) serveCreateSet(w http.ResponseWriter, r *http.Request) {
	var s scaleset.RunnerScaleSet
	if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
		f.t.Errorf("decode create: %v", err)
	}
	f.mu.Lock()
	f.nextID++
	s.ID = f.nextID
	f.sets[s.ID] = &s
	f.mu.Unlock()
	writeJSON(w, http.StatusOK, s)
}

func (f *fakeGitHub) serveSet(w http.ResponseWriter, r *http.Request, parts []string) {
	id, _ := strconv.Atoi(parts[0])
	f.mu.Lock()
	s, ok := f.sets[id]
	f.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"typeName": "NotFound", "message": "no such set"})
		return
	}
	switch {
	case len(parts) == 1 && r.Method == http.MethodGet:
		f.serveReadBack(w, s)
	case len(parts) == 1 && r.Method == http.MethodDelete:
		f.mu.Lock()
		delete(f.sets, id)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case parts[1] == "generatejitconfig":
		f.serveJIT(w, r)
	case parts[1] == "sessions":
		f.serveSession(w, r, s)
	case parts[1] == "acquirejobs":
		var ids []int64
		_ = json.NewDecoder(r.Body).Decode(&ids)
		f.mu.Lock()
		f.acquired = append(f.acquired, ids)
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"count": len(ids), "value": ids})
	default:
		f.t.Errorf("unexpected set request %s %s", r.Method, r.URL)
	}
}

func (f *fakeGitHub) serveReadBack(w http.ResponseWriter, s *scaleset.RunnerScaleSet) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := *s
	out.Labels = nil
	for _, l := range s.Labels {
		if !contains(f.dropLabels, l.Name) {
			out.Labels = append(out.Labels, l)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func (f *fakeGitHub) serveJIT(w http.ResponseWriter, r *http.Request) {
	var in scaleset.RunnerScaleSetJitRunnerSetting
	_ = json.NewDecoder(r.Body).Decode(&in)
	out := scaleset.RunnerScaleSetJitRunnerConfig{EncodedJITConfig: "jit-for-" + in.Name}
	f.mu.Lock()
	noRunner := f.jitNoRunner
	f.mu.Unlock()
	if !noRunner {
		out.Runner = &scaleset.RunnerReference{ID: 4242, Name: in.Name}
	}
	writeJSON(w, http.StatusOK, out)
}

func (f *fakeGitHub) serveSession(w http.ResponseWriter, r *http.Request, s *scaleset.RunnerScaleSet) {
	if r.Method == http.MethodDelete {
		f.mu.Lock()
		f.sessions--
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var in scaleset.RunnerScaleSetSession
	_ = json.NewDecoder(r.Body).Decode(&in)
	f.mu.Lock()
	if f.conflicts > 0 {
		f.conflicts--
		f.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"typeName": "SessionConflict", "message": "session exists"})
		return
	}
	f.sessions++
	st := f.sessionStats
	f.mu.Unlock()
	writeJSON(w, http.StatusOK, scaleset.RunnerScaleSetSession{
		SessionID: [16]byte{1, 2, 3}, OwnerName: in.OwnerName, RunnerScaleSet: s,
		MessageQueueURL: f.srv.URL + "/queue", MessageQueueAccessToken: "mq-token", Statistics: &st,
	})
}

// serveQueue hands out queued messages; with none left it long-polls until
// the client gives up (as GitHub does), so the listener never spins.
func (f *fakeGitHub) serveQueue(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	var body string
	if len(f.messages) > 0 {
		body, f.messages = f.messages[0], f.messages[1:]
	}
	f.mu.Unlock()
	if body != "" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
		return
	}
	select {
	case <-r.Context().Done():
	case <-f.done:
	}
}

// queueMessage builds a RunnerScaleSetJobMessages response body.
func queueMessage(t *testing.T, id int, assigned int, jobs ...map[string]any) string {
	t.Helper()
	inner, err := json.Marshal(jobs)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(map[string]any{"messageId": id, "messageType": "RunnerScaleSetJobMessages", "body": string(inner),
		"statistics": map[string]int{"totalAssignedJobs": assigned}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func testPrivateKeyPEM(t *testing.T) string {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
}

func (f *fakeGitHub) openSessions() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions
}
