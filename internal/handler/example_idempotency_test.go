package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hibiken/asynq"

	"github.com/arixbit/ginblade/internal/errcode"
	"github.com/arixbit/ginblade/internal/service"
	"github.com/arixbit/ginblade/pkg/response"
)

// taskResponseData is the data payload of the task submission envelope.
type taskResponseData struct {
	Queued    bool   `json:"queued"`
	RequestID string `json:"request_id"`
	TaskID    string `json:"task_id"`
}

func newTaskRouter(svc *service.ExampleService) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "test-trace")
		c.Next()
	})
	h := NewExampleHandler(svc)
	r.POST("/examples", h.Create)
	r.GET("/examples", h.List)
	r.POST("/examples/tasks", h.EnqueueTask)
	return r
}

func postTaskRequest(t *testing.T, r *gin.Engine, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/examples/tasks", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func decodeTaskEnvelope(t *testing.T, w *httptest.ResponseRecorder) (response.Response, taskResponseData) {
	t.Helper()
	var env response.Response
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal envelope %q: %v", w.Body.String(), err)
	}
	var data taskResponseData
	if env.Code == 0 {
		raw, err := json.Marshal(env.Data)
		if err != nil {
			t.Fatalf("marshal data: %v", err)
		}
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatalf("unmarshal task data %s: %v", raw, err)
		}
	}
	return env, data
}

// countingTaskQueue is a mock queue that counts Enqueue calls and can fail the
// first N attempts.
type countingTaskQueue struct {
	mu        sync.Mutex
	calls     int
	failCalls int
}

func (q *countingTaskQueue) Available() bool { return true }

func (q *countingTaskQueue) Enqueue(_ context.Context, _ *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
	q.mu.Lock()
	q.calls++
	fail := q.failCalls > 0
	if fail {
		q.failCalls--
	}
	q.mu.Unlock()

	if fail {
		return nil, staticError{msg: "queue boom"}
	}
	return &asynq.TaskInfo{ID: "http-task-id"}, nil
}

func (q *countingTaskQueue) callCount() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.calls
}

type staticError struct{ msg string }

func (e staticError) Error() string { return e.msg }

// A3 at HTTP layer: missing or malformed request_id yields the parameter error
// code and never reaches the queue.
func TestHTTPEnqueueTaskRequestIDValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"missing", `{"name":"demo"}`},
		{"empty", `{"name":"demo","request_id":""}`},
		{"blank", `{"name":"demo","request_id":"   "}`},
		{"bad charset", `{"name":"demo","request_id":"bad id!"}`},
		{"slash", `{"name":"demo","request_id":"a/b"}`},
		{"wrong type", `{"name":"demo","request_id":123}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := &countingTaskQueue{}
			svc := service.NewExampleService(&mockExampleRepo{}, q)
			r := newTaskRouter(svc)

			w := postTaskRequest(t, r, tc.body)
			env, _ := decodeTaskEnvelope(t, w)
			if env.Code != errcode.InvalidParams.Code() {
				t.Fatalf("expected code %d, got %d (body: %s)", errcode.InvalidParams.Code(), env.Code, w.Body.String())
			}
			if q.callCount() != 0 {
				t.Fatalf("expected zero enqueue calls, got %d", q.callCount())
			}
		})
	}
}

// A1 at HTTP layer: repeated identical submissions return the same success
// envelope and enqueue exactly one task.
func TestHTTPEnqueueTaskDuplicateReturnsIdenticalSuccess(t *testing.T) {
	q := &countingTaskQueue{}
	svc := service.NewExampleService(&mockExampleRepo{}, q)
	r := newTaskRouter(svc)
	body := `{"name":"dup-name","request_id":"http-dup-1"}`

	w1 := postTaskRequest(t, r, body)
	env1, data1 := decodeTaskEnvelope(t, w1)
	if env1.Code != 0 {
		t.Fatalf("first request failed: %s", w1.Body.String())
	}
	if !data1.Queued || data1.RequestID != "http-dup-1" || data1.TaskID != "http-task-id" {
		t.Fatalf("unexpected first data: %+v", data1)
	}

	w2 := postTaskRequest(t, r, body)
	env2, data2 := decodeTaskEnvelope(t, w2)
	if env2.Code != 0 {
		t.Fatalf("duplicate request failed: %s", w2.Body.String())
	}
	if data1 != data2 {
		t.Fatalf("duplicate data differs: %+v vs %+v", data1, data2)
	}
	if w1.Body.String() != w2.Body.String() {
		t.Fatalf("duplicate response body differs:\nfirst:  %s\nsecond: %s", w1.Body.String(), w2.Body.String())
	}
	if q.callCount() != 1 {
		t.Fatalf("expected exactly 1 enqueue, got %d", q.callCount())
	}
}

// A2 at HTTP layer: distinct request ids with the same name each enqueue.
func TestHTTPEnqueueTaskDistinctRequestIDs(t *testing.T) {
	q := &countingTaskQueue{}
	svc := service.NewExampleService(&mockExampleRepo{}, q)
	r := newTaskRouter(svc)

	for _, id := range []string{"http-a", "http-b"} {
		w := postTaskRequest(t, r, `{"name":"same","request_id":"`+id+`"}`)
		env, data := decodeTaskEnvelope(t, w)
		if env.Code != 0 || !data.Queued {
			t.Fatalf("id %s failed: code=%d body=%s", id, env.Code, w.Body.String())
		}
	}
	if q.callCount() != 2 {
		t.Fatalf("expected 2 enqueues for distinct ids, got %d", q.callCount())
	}
}

// A5 at HTTP layer: concurrent identical submissions produce one enqueue and
// every caller gets the same success.
func TestHTTPEnqueueTaskConcurrentSameRequestID(t *testing.T) {
	q := &countingTaskQueue{}
	svc := service.NewExampleService(&mockExampleRepo{}, q)
	r := newTaskRouter(svc)

	const n = 32
	var wg sync.WaitGroup
	responses := make(chan *httptest.ResponseRecorder, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			responses <- postTaskRequest(t, r, `{"name":"concurrent","request_id":"http-concurrent-1"}`)
		}()
	}
	close(start)
	wg.Wait()
	close(responses)

	var first *taskResponseData
	seen := 0
	for w := range responses {
		env, data := decodeTaskEnvelope(t, w)
		if env.Code != 0 {
			t.Fatalf("concurrent request got code %d: %s", env.Code, w.Body.String())
		}
		if first == nil {
			first = &data
		} else if data != *first {
			t.Fatalf("concurrent response data inconsistent: %+v vs %+v", data, *first)
		}
		seen++
	}
	if seen != n {
		t.Fatalf("expected %d responses, got %d", n, seen)
	}
	if q.callCount() != 1 {
		t.Fatalf("expected exactly 1 enqueue under HTTP concurrency, got %d", q.callCount())
	}
}

// A4 at HTTP layer: a failed delivery tells the caller it was not delivered;
// the same request_id can then succeed after the queue recovers.
func TestHTTPEnqueueTaskFailureThenRetry(t *testing.T) {
	q := &countingTaskQueue{failCalls: 1}
	svc := service.NewExampleService(&mockExampleRepo{}, q)
	r := newTaskRouter(svc)
	body := `{"name":"retry","request_id":"http-retry-1"}`

	w1 := postTaskRequest(t, r, body)
	env1, _ := decodeTaskEnvelope(t, w1)
	if env1.Code != errcode.QueueError.Code() {
		t.Fatalf("first attempt: expected queue error %d, got %d body=%s",
			errcode.QueueError.Code(), env1.Code, w1.Body.String())
	}

	w2 := postTaskRequest(t, r, body)
	env2, data2 := decodeTaskEnvelope(t, w2)
	if env2.Code != 0 || !data2.Queued {
		t.Fatalf("retry expected success, got code=%d body=%s", env2.Code, w2.Body.String())
	}
	if q.callCount() != 2 {
		t.Fatalf("expected 2 queue attempts (failed + retry), got %d", q.callCount())
	}

	// The retried id is now deduplicated: one more submission does not enqueue.
	w3 := postTaskRequest(t, r, body)
	env3, data3 := decodeTaskEnvelope(t, w3)
	if env3.Code != 0 || !data3.Queued || data3.RequestID != "http-retry-1" {
		t.Fatalf("post-retry duplicate expected stable success, got code=%d body=%s", env3.Code, w3.Body.String())
	}
	if q.callCount() != 2 {
		t.Fatalf("duplicate after success enqueued again: calls=%d", q.callCount())
	}
}

// A6 at HTTP layer: while a submission is in flight when shutdown closes the
// gate, a new submission is explicitly rejected as shutting down; the in-flight
// request still completes with a success that matches the single queue delivery.
func TestHTTPEnqueueTaskShutdownDrainsInFlight(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int64
	q := &mockExampleQueue{
		available: true,
		enqueueFunc: func(_ context.Context, _ *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
			calls.Add(1)
			close(entered)
			<-release
			return &asynq.TaskInfo{ID: "drain-task"}, nil
		},
	}

	gate := service.NewSubmitGate()
	svc := service.NewExampleService(&mockExampleRepo{}, q).WithSubmitGate(gate)
	r := newTaskRouter(svc)

	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		firstDone <- postTaskRequest(t, r, `{"name":"drain","request_id":"http-drain-inflight"}`)
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight submission never reached the queue")
	}

	// Shutdown signal arrives: close the admission gate.
	gate.Close()

	// A new submission during drain must get an explicit not-delivered answer.
	wReject := postTaskRequest(t, r, `{"name":"drain","request_id":"http-drain-after-close"}`)
	envReject, _ := decodeTaskEnvelope(t, wReject)
	if envReject.Code != errcode.ServiceShuttingDown.Code() {
		t.Fatalf("expected SERVICE_SHUTTING_DOWN(%d), got code %d body=%s",
			errcode.ServiceShuttingDown.Code(), envReject.Code, wReject.Body.String())
	}

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected only the in-flight queue call, got %d", got)
	}

	// Let the in-flight delivery finish.
	close(release)

	var wFirst *httptest.ResponseRecorder
	select {
	case wFirst = <-firstDone:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight HTTP request did not complete")
	}
	envFirst, dataFirst := decodeTaskEnvelope(t, wFirst)
	if envFirst.Code != 0 || !dataFirst.Queued || dataFirst.RequestID != "http-drain-inflight" {
		t.Fatalf("in-flight response inconsistent with queue state: code=%d body=%s", envFirst.Code, wFirst.Body.String())
	}

	gate.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("drain must deliver exactly one task, got %d calls", got)
	}
}
