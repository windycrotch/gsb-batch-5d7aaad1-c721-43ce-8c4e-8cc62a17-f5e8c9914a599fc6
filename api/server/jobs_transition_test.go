package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alfg/openencoder/api/jobflow"
	"github.com/alfg/openencoder/api/testsupport"
	"github.com/alfg/openencoder/api/types"
	"github.com/gin-gonic/gin"
	"github.com/gocraft/work"
	"github.com/gomodule/redigo/redis"
	"golang.org/x/crypto/bcrypt"
)

type routerHarness struct {
	t     *testing.T
	r     *gin.Engine
	env   *testsupport.DBEnv
	red   *testsupport.RedisEnv
	ns    string
	token string
}

func setupRouterHarness(t *testing.T) *routerHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)

	env := testsupport.NewDBEnv(t, "server")
	red := testsupport.NewRedisEnv(t)
	ns := "oe_server_" + sanitizeTestName(t.Name())

	oldEnqueuer := enqueuer
	enqueuer = red.NewEnqueuer(ns)
	t.Cleanup(func() { enqueuer = oldEnqueuer })

	// A real Redis endpoint is persistent across test runs; remove any
	// messages left under this test-derived namespace by earlier runs so
	// queue-count assertions only see this run's deliveries. miniredis is
	// fresh per test and the DEL is a no-op there.
	purgeQueueKey(t, red.Addr, ns+":jobs:encode")

	r := gin.New()
	r.Use(gin.Recovery())
	registerRoutes(r)

	h := &routerHarness{t: t, r: r, env: env, red: red, ns: ns}
	h.token = h.loginAdmin()
	return h
}

func sanitizeTestName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	s := b.String()
	if len(s) > 60 {
		s = s[len(s)-60:]
	}
	return s
}

func (h *routerHarness) loginAdmin() string {
	h.t.Helper()
	body := `{"username":"testadmin","password":"` + testsupport.TestAdminPassword + `"}`
	w := h.do(http.MethodPost, "/api/login", "", strings.NewReader(body), "application/json")
	if w.Code != http.StatusOK {
		h.t.Fatalf("login failed: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Token == "" {
		h.t.Fatalf("login response missing token: %s", w.Body.String())
	}
	return resp.Token
}

func (h *routerHarness) loginUser(username, password, role string) string {
	h.t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.env.DB.Exec(
		`INSERT INTO users (username, password, role, force_password_reset, active)
		 VALUES ($1, $2, $3, false, true)
		 ON CONFLICT (username) DO UPDATE SET password = EXCLUDED.password, role = EXCLUDED.role, active = true`,
		username, string(hash), role); err != nil {
		h.t.Fatalf("seed user %s: %v", username, err)
	}
	body := `{"username":"` + username + `","password":"` + password + `"}`
	w := h.do(http.MethodPost, "/api/login", "", strings.NewReader(body), "application/json")
	if w.Code != http.StatusOK {
		h.t.Fatalf("login %s failed: %d %s", username, w.Code, w.Body.String())
	}
	var resp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Token == "" {
		h.t.Fatalf("login %s token missing: %s", username, w.Body.String())
	}
	return resp.Token
}

func (h *routerHarness) do(method, path, token string, body io.Reader, contentType string) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequest(method, path, body)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.r.ServeHTTP(w, req)
	return w
}

func (h *routerHarness) doJSON(method, path, token string, payload interface{}) *httptest.ResponseRecorder {
	h.t.Helper()
	var reader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			h.t.Fatal(err)
		}
		reader = bytes.NewReader(b)
	}
	return h.do(method, path, token, reader, "application/json")
}

func (h *routerHarness) decode(w *httptest.ResponseRecorder) map[string]interface{} {
	h.t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		h.t.Fatalf("decode response %q: %v", w.Body.String(), err)
	}
	return m
}

// purgeQueueKey deletes a Redis list key so a persistent real Redis cannot
// leak messages from earlier test runs into queue-count assertions.
func purgeQueueKey(t *testing.T, addr, key string) {
	t.Helper()
	conn, err := redis.Dial("tcp", addr, redis.DialConnectTimeout(2*time.Second))
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = conn.Do("DEL", key)
}

// queueMessages reads all JSON messages currently in the work queue key.
func (h *routerHarness) queueMessages(jobName string) []map[string]interface{} {
	h.t.Helper()
	conn, err := redis.Dial("tcp", h.red.Addr, redis.DialConnectTimeout(2*time.Second))
	if err != nil {
		h.t.Fatalf("redis dial: %v", err)
	}
	defer conn.Close()
	key := h.ns + ":jobs:" + jobName
	raw, err := redis.Strings(conn.Do("LRANGE", key, 0, -1))
	if err != nil {
		h.t.Fatalf("lrange %s: %v", key, err)
	}
	msgs := make([]map[string]interface{}, 0, len(raw))
	for _, s := range raw {
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			h.t.Fatalf("decode queue message: %v", err)
		}
		msgs = append(msgs, m)
	}
	return msgs
}

func (h *routerHarness) cancel(id int64, token string) *httptest.ResponseRecorder {
	return h.doJSON(http.MethodPost, "/api/jobs/"+strconv.FormatInt(id, 10)+"/cancel", token, nil)
}

func (h *routerHarness) restart(id int64, token string) *httptest.ResponseRecorder {
	return h.doJSON(http.MethodPost, "/api/jobs/"+strconv.FormatInt(id, 10)+"/restart", token, nil)
}

// A1/A7 server side: a queued job cancelled through the real endpoint lands
// in cancelled and the status polling endpoint reports it.
func TestCancelEndpoint_QueuedJobCancelled(t *testing.T) {
	h := setupRouterHarness(t)
	id, _ := testsupport.CreateJobRow(t, h.env.DB, types.JobQueued, 1)

	w := h.cancel(id, h.token)
	if w.Code != http.StatusOK {
		t.Fatalf("cancel status = %d body=%s", w.Code, w.Body.String())
	}
	body := h.decode(w)
	if body["result"] != jobflow.ResultCancelled || body["changed"] != true {
		t.Fatalf("unexpected cancel body: %v", body)
	}
	if gen, _ := body["generation"].(float64); int64(gen) != 1 {
		t.Fatalf("cancel generation = %v", body["generation"])
	}
	st := testsupport.GetJobState(t, h.env.DB, id)
	if st.Status != types.JobCancelled {
		t.Fatalf("db status = %q", st.Status)
	}

	// The polling endpoint used by the console reflects the final state.
	sw := h.do(http.MethodGet, "/api/jobs/"+strconv.FormatInt(id, 10)+"/status", h.token, nil, "")
	if sw.Code != http.StatusOK {
		t.Fatalf("status endpoint code = %d", sw.Code)
	}
	sb := h.decode(sw)
	if sb["job_status"] != types.JobCancelled {
		t.Fatalf("job_status = %v body=%s", sb["job_status"], sw.Body.String())
	}
}

func TestCancelEndpoint_RequiresAuthAndRole(t *testing.T) {
	h := setupRouterHarness(t)
	id, _ := testsupport.CreateJobRow(t, h.env.DB, types.JobQueued, 1)

	// No token at all -> JWT middleware rejects.
	w := h.cancel(id, "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated cancel code = %d, want 401 body=%s", w.Code, w.Body.String())
	}

	// A guest role passes the JWT middleware but the handler role check
	// rejects it with a clear 401.
	guestToken := h.loginUser("guestuser", "guestpass123", RoleGuest)
	w = h.cancel(id, guestToken)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("guest cancel code = %d, want 401 body=%s", w.Code, w.Body.String())
	}
	st := testsupport.GetJobState(t, h.env.DB, id)
	if st.Status != types.JobQueued {
		t.Fatalf("guest cancel mutated status to %q", st.Status)
	}
}

// A5: cancelling a completed job returns a recognizable conflict and the
// completed row is untouched.
func TestCancelEndpoint_CompletedReturnsRecognizableConflict(t *testing.T) {
	h := setupRouterHarness(t)
	id, _ := testsupport.CreateJobRow(t, h.env.DB, types.JobCompleted, 1)

	w := h.cancel(id, h.token)
	if w.Code != http.StatusConflict {
		t.Fatalf("cancel completed code = %d body=%s", w.Code, w.Body.String())
	}
	body := h.decode(w)
	if body["error_code"] != string(jobflow.CodeCompleted) {
		t.Fatalf("error_code = %v body=%v", body["error_code"], body)
	}
	if body["current_status"] != types.JobCompleted {
		t.Fatalf("current_status = %v", body["current_status"])
	}
	if st := testsupport.GetJobState(t, h.env.DB, id); st.Status != types.JobCompleted {
		t.Fatalf("completed job mutated to %q", st.Status)
	}
}

func TestCancelEndpoint_ErrorReturnsConflict(t *testing.T) {
	h := setupRouterHarness(t)
	id, _ := testsupport.CreateJobRow(t, h.env.DB, types.JobError, 1)

	w := h.cancel(id, h.token)
	if w.Code != http.StatusConflict {
		t.Fatalf("cancel error code = %d body=%s", w.Code, w.Body.String())
	}
	if h.decode(w)["error_code"] != string(jobflow.CodeFailed) {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Repeated cancel of an already-cancelled job is an explicit idempotent
// success rather than a silent state rewrite.
func TestCancelEndpoint_AlreadyCancelledIsExplicitIdempotent(t *testing.T) {
	h := setupRouterHarness(t)
	id, _ := testsupport.CreateJobRow(t, h.env.DB, types.JobCancelled, 1)

	w := h.cancel(id, h.token)
	if w.Code != http.StatusOK {
		t.Fatalf("repeat cancel code = %d body=%s", w.Code, w.Body.String())
	}
	body := h.decode(w)
	if body["result"] != jobflow.ResultAlreadyCancelled || body["changed"] != false {
		t.Fatalf("expected idempotent already_cancelled, got %v", body)
	}
}

func TestCancelEndpoint_NotFound(t *testing.T) {
	h := setupRouterHarness(t)
	w := h.cancel(999999, h.token)
	if w.Code != http.StatusNotFound {
		t.Fatalf("cancel missing code = %d body=%s", w.Code, w.Body.String())
	}
	if h.decode(w)["error_code"] != string(jobflow.CodeNotFound) {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// A3: restarting a cancelled job bumps generation, resets progress/speed/fps
// to initial values, moves through restarting and publishes a gen-tagged
// queue message.
func TestRestartEndpoint_CancelledResetsAndPublishesGeneration(t *testing.T) {
	h := setupRouterHarness(t)
	id, guid := testsupport.CreateJobRow(t, h.env.DB, types.JobCancelled, 1)
	if _, err := h.env.DB.Exec(`UPDATE encode SET progress=90, speed='9x', fps=120 WHERE job_id=$1`, id); err != nil {
		t.Fatal(err)
	}

	w := h.restart(id, h.token)
	if w.Code != http.StatusOK {
		t.Fatalf("restart code = %d body=%s", w.Code, w.Body.String())
	}
	body := h.decode(w)
	if body["result"] != jobflow.ResultRestarted || body["changed"] != true {
		t.Fatalf("unexpected restart body: %v", body)
	}
	if gen, _ := body["generation"].(float64); int64(gen) != 2 {
		t.Fatalf("response generation = %v", body["generation"])
	}

	st := testsupport.GetJobState(t, h.env.DB, id)
	if st.Status != types.JobRestarting || st.Generation != 2 {
		t.Fatalf("db state = %+v", st)
	}
	if st.Progress != 0 || st.Speed.Valid || (st.FPS.Valid && st.FPS.Float64 != 0) {
		t.Fatalf("counters not reset to initial values: %+v", st)
	}

	msgs := h.queueMessages("encode")
	if len(msgs) != 1 {
		t.Fatalf("queue messages = %d, want 1", len(msgs))
	}
	args, ok := msgs[0]["args"].(map[string]interface{})
	if !ok {
		t.Fatalf("message args missing: %#v", msgs[0])
	}
	if args["guid"] != guid {
		t.Fatalf("queued guid = %v want %s", args["guid"], guid)
	}
	if gen, _ := args["generation"].(float64); int64(gen) != 2 {
		t.Fatalf("queued generation = %v want 2", args["generation"])
	}
}

func TestRestartEndpoint_ErrorAlsoRestarts(t *testing.T) {
	h := setupRouterHarness(t)
	id, _ := testsupport.CreateJobRow(t, h.env.DB, types.JobError, 1)

	w := h.restart(id, h.token)
	if w.Code != http.StatusOK {
		t.Fatalf("restart error job code = %d body=%s", w.Code, w.Body.String())
	}
	st := testsupport.GetJobState(t, h.env.DB, id)
	if st.Status != types.JobRestarting || st.Generation != 2 {
		t.Fatalf("db state = %+v", st)
	}
	if st.Progress != 0 {
		t.Fatalf("progress not reset: %+v", st)
	}
}

// A5: restarting live (including an in-flight restart) or completed jobs is
// rejected with a stable code, leaves the row and generation untouched, and
// enqueues nothing. Two consecutive restarts on an encoding job both fail.
func TestRestartEndpoint_ActiveAndCompletedRejected(t *testing.T) {
	h := setupRouterHarness(t)

	for _, status := range []string{
		types.JobQueued, types.JobRestarting, types.JobDownloading,
		types.JobProbing, types.JobEncoding, types.JobUploading,
	} {
		id, _ := testsupport.CreateJobRow(t, h.env.DB, status, 1)

		w1 := h.restart(id, h.token)
		if w1.Code != http.StatusConflict {
			t.Fatalf("restart %s code = %d body=%s", status, w1.Code, w1.Body.String())
		}
		if h.decode(w1)["error_code"] != string(jobflow.CodeAlreadyRunning) {
			t.Fatalf("restart %s error_code = %s", status, w1.Body.String())
		}

		// A second, repeated restart must also be rejected and must not
		// create a second parallel execution.
		w2 := h.restart(id, h.token)
		if w2.Code != http.StatusConflict {
			t.Fatalf("repeat restart %s code = %d", status, w2.Code)
		}

		st := testsupport.GetJobState(t, h.env.DB, id)
		if st.Status != status || st.Generation != 1 {
			t.Fatalf("row mutated after reject: %+v", st)
		}
	}

	id, _ := testsupport.CreateJobRow(t, h.env.DB, types.JobCompleted, 1)
	w := h.restart(id, h.token)
	if w.Code != http.StatusConflict {
		t.Fatalf("restart completed code = %d", w.Code)
	}
	if h.decode(w)["error_code"] != string(jobflow.CodeCompleted) {
		t.Fatalf("expected JOB_COMPLETED, body=%s", w.Body.String())
	}
	st := testsupport.GetJobState(t, h.env.DB, id)
	if st.Status != types.JobCompleted || st.Generation != 1 {
		t.Fatalf("completed row mutated: %+v", st)
	}

	if msgs := h.queueMessages("encode"); len(msgs) != 0 {
		t.Fatalf("rejected restarts enqueued %d messages", len(msgs))
	}
}

// A6: restart with a dead Redis returns a recognizable 502 and rolls the
// row back to cancelled instead of leaving it looking restarting/queued.
func TestRestartEndpoint_EnqueueFailureReturnsRecognizableAndRollsBack(t *testing.T) {
	h := setupRouterHarness(t)
	id, _ := testsupport.CreateJobRow(t, h.env.DB, types.JobCancelled, 1)

	deadPool := &redis.Pool{
		Dial: func() (redis.Conn, error) {
			return redis.Dial("tcp", testsupport.DeadRedisAddr, redis.DialConnectTimeout(500*time.Millisecond))
		},
	}
	old := enqueuer
	enqueuer = work.NewEnqueuer("oe_dead_"+h.ns, deadPool)
	t.Cleanup(func() { enqueuer = old })

	w := h.restart(id, h.token)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d body=%s", w.Code, w.Body.String())
	}
	body := h.decode(w)
	if body["error_code"] != string(jobflow.CodeEnqueueFailed) {
		t.Fatalf("error_code = %v body=%v", body["error_code"], body)
	}
	st := testsupport.GetJobState(t, h.env.DB, id)
	if st.Status != types.JobCancelled {
		t.Fatalf("status = %q, want cancelled (rollback)", st.Status)
	}
}

// Create path preserves the baseline contract and tags generation 1.
func TestCreateJob_PersistsThenEnqueuesGenerationOne(t *testing.T) {
	h := setupRouterHarness(t)

	payload := map[string]string{
		"preset": "test_preset",
		"source": "https://example.com/input.mp4",
		"dest":   "out-bucket/",
	}
	w := h.doJSON(http.MethodPost, "/api/jobs", h.token, payload)
	if w.Code != http.StatusCreated {
		t.Fatalf("create code = %d body=%s", w.Code, w.Body.String())
	}
	body := h.decode(w)
	job, ok := body["job"].(map[string]interface{})
	if !ok {
		t.Fatalf("response missing job: %v", body)
	}
	id := int64(job["id"].(float64))
	if gen, _ := job["generation"].(float64); int64(gen) != 1 {
		t.Fatalf("new job generation = %v want 1", job["generation"])
	}
	st := testsupport.GetJobState(t, h.env.DB, id)
	if st.Status != types.JobQueued || st.Generation != 1 || st.Progress != 0 {
		t.Fatalf("new job state = %+v", st)
	}
	msgs := h.queueMessages("encode")
	if len(msgs) != 1 {
		t.Fatalf("queue messages = %d want 1", len(msgs))
	}
	args := msgs[0]["args"].(map[string]interface{})
	if gen, _ := args["generation"].(float64); int64(gen) != 1 {
		t.Fatalf("create message generation = %v", args["generation"])
	}
}

// A6 create side: enqueue failure must not leave a queued job with no
// message; the API returns a recognizable failure and the row is parked in
// error where the operator can restart it.
func TestCreateJob_EnqueueFailureMarksErrorAndReports(t *testing.T) {
	h := setupRouterHarness(t)

	deadPool := &redis.Pool{
		Dial: func() (redis.Conn, error) {
			return redis.Dial("tcp", testsupport.DeadRedisAddr, redis.DialConnectTimeout(500*time.Millisecond))
		},
	}
	old := enqueuer
	enqueuer = work.NewEnqueuer("oe_dead_create_"+h.ns, deadPool)
	t.Cleanup(func() { enqueuer = old })

	payload := map[string]string{
		"preset": "test_preset",
		"source": "input.mp4",
		"dest":   "out/",
	}
	w := h.doJSON(http.MethodPost, "/api/jobs", h.token, payload)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d body=%s", w.Code, w.Body.String())
	}
	body := h.decode(w)
	if body["error_code"] != string(jobflow.CodeEnqueueFailed) {
		t.Fatalf("error_code = %v", body["error_code"])
	}
	job, ok := body["job"].(map[string]interface{})
	if !ok {
		t.Fatalf("error response missing job: %s", w.Body.String())
	}
	id := int64(job["id"].(float64))
	st := testsupport.GetJobState(t, h.env.DB, id)
	if st.Status != types.JobError {
		t.Fatalf("created job status after enqueue failure = %q, want error", st.Status)
	}
}

// Full cancel -> restart -> cancel -> restart cycle with generation
// monotonicity and one queue message per restart.
func TestCancelRestartCycle_RepeatedTransitions(t *testing.T) {
	h := setupRouterHarness(t)
	id, guid := testsupport.CreateJobRow(t, h.env.DB, types.JobQueued, 1)

	if w := h.cancel(id, h.token); w.Code != 200 {
		t.Fatalf("cancel1: %d %s", w.Code, w.Body.String())
	}
	if w := h.restart(id, h.token); w.Code != 200 {
		t.Fatalf("restart1: %d %s", w.Code, w.Body.String())
	}
	st := testsupport.GetJobState(t, h.env.DB, id)
	if st.Status != types.JobRestarting || st.Generation != 2 {
		t.Fatalf("after restart1: %+v", st)
	}

	// Cancel the restarting (queued, not yet picked) attempt.
	if w := h.cancel(id, h.token); w.Code != 200 {
		t.Fatalf("cancel2: %d %s", w.Code, w.Body.String())
	}
	st = testsupport.GetJobState(t, h.env.DB, id)
	if st.Status != types.JobCancelled || st.Generation != 2 {
		t.Fatalf("after cancel2: %+v", st)
	}

	if w := h.restart(id, h.token); w.Code != 200 {
		t.Fatalf("restart2: %d %s", w.Code, w.Body.String())
	}
	st = testsupport.GetJobState(t, h.env.DB, id)
	if st.Status != types.JobRestarting || st.Generation != 3 {
		t.Fatalf("after restart2: %+v", st)
	}

	msgs := h.queueMessages("encode")
	if len(msgs) != 2 {
		t.Fatalf("expected 2 restart messages, got %d", len(msgs))
	}
	gens := map[int64]bool{}
	for _, m := range msgs {
		args := m["args"].(map[string]interface{})
		if args["guid"] != guid {
			t.Fatalf("unexpected guid %v", args["guid"])
		}
		gens[int64(args["generation"].(float64))] = true
	}
	if !gens[2] || !gens[3] {
		t.Fatalf("queue generations = %v, want 2 and 3", gens)
	}
}
