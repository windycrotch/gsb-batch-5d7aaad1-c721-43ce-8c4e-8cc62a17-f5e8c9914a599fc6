//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"

	"github.com/arixbit/ginblade/internal/idempotency"
	"github.com/arixbit/ginblade/internal/service"
	"github.com/arixbit/ginblade/internal/task"
	"github.com/arixbit/ginblade/internal/taskqueue"
	"github.com/arixbit/ginblade/internal/worker"
)

type integrationEnv struct {
	t         *testing.T
	ctx       context.Context
	redisAddr string
	redisPass string
	cacheDB   int
	queueDB   int
	cacheRDB  *redis.Client
	queueOpt  asynq.RedisClientOpt
	asynqCli  *asynq.Client
	inspector *asynq.Inspector
	idemStore *idempotency.RedisStore
}

func newIntegrationEnv(t *testing.T) *integrationEnv {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)

	addr := requireEnv(t, "TEST_REDIS_ADDR")
	pass := os.Getenv("TEST_REDIS_PASSWORD")
	cacheDB := requireIntEnv(t, "TEST_REDIS_CACHE_DB")
	queueDB := requireIntEnv(t, "TEST_REDIS_QUEUE_DB")

	cacheRDB := redis.NewClient(&redis.Options{Addr: addr, Password: pass, DB: cacheDB})
	if err := cacheRDB.Ping(ctx).Err(); err != nil {
		t.Fatalf("ping cache redis db %d: %v", cacheDB, err)
	}
	t.Cleanup(func() { _ = cacheRDB.Close() })

	queueOpt := asynq.RedisClientOpt{Addr: addr, Password: pass, DB: queueDB}
	asynqCli := asynq.NewClient(queueOpt)
	t.Cleanup(func() { _ = asynqCli.Close() })

	inspector := asynq.NewInspector(queueOpt)
	t.Cleanup(func() { _ = inspector.Close() })

	// Fail fast if the queue DB is unreachable.
	if err := asynqCli.Ping(); err != nil {
		t.Fatalf("ping queue redis db %d: %v", queueDB, err)
	}

	return &integrationEnv{
		t:         t,
		ctx:       ctx,
		redisAddr: addr,
		redisPass: pass,
		cacheDB:   cacheDB,
		queueDB:   queueDB,
		cacheRDB:  cacheRDB,
		queueOpt:  queueOpt,
		asynqCli:  asynqCli,
		inspector: inspector,
		idemStore: idempotency.NewRedisStore(cacheRDB),
	}
}

func (e *integrationEnv) newService(queue *taskqueue.Queue) *service.ExampleService {
	return service.NewExampleService(nil, queue).WithIdempotencyStore(e.idemStore)
}

func (e *integrationEnv) realQueue() *taskqueue.Queue {
	return taskqueue.NewQueue(asynq.NewClient(e.queueOpt))
}

// countPendingByRequestID lists pending tasks in queue and counts those whose
// payload carries the given request id.
func (e *integrationEnv) countPendingByRequestID(queueName, requestID string) int {
	e.t.Helper()

	var count int
	page := 1
	for {
		infos, err := e.inspector.ListPendingTasks(queueName, page, 100)
		if err != nil {
			e.t.Fatalf("list pending tasks in %s: %v", queueName, err)
		}
		for _, info := range infos {
			var p task.ExamplePayload
			if err := json.Unmarshal(info.Payload, &p); err == nil && p.RequestID == requestID {
				count++
			}
		}
		if len(infos) < 100 {
			return count
		}
		page++
	}
}

// A1/A2/A5 against real Redis: serial duplicates and concurrent submissions
// of one request id produce a single queued task with a stable result, while
// distinct request ids produce separate tasks.
func TestIntegrationIdempotentSubmission(t *testing.T) {
	env := newIntegrationEnv(t)
	ctx := env.ctx
	svc := env.newService(env.realQueue())

	ridSerial := "integ-serial-" + uuid.NewString()
	req := &service.EnqueueExampleTaskReq{Name: "integ-demo", RequestID: ridSerial}

	first, err := svc.EnqueueTask(ctx, req)
	if err != nil {
		t.Fatalf("first submit: %v", err)
	}
	second, err := svc.EnqueueTask(ctx, req)
	if err != nil {
		t.Fatalf("serial duplicate submit: %v", err)
	}
	if *first != *second {
		t.Fatalf("serial results differ: %+v vs %+v", *first, *second)
	}
	if !first.Queued || first.RequestID != ridSerial {
		t.Fatalf("unexpected result: %+v", first)
	}

	deterministicID := idempotency.TaskIDFor(ridSerial)
	info, err := env.inspector.GetTaskInfo("default", deterministicID)
	if err != nil {
		t.Fatalf("inspect deterministic task %s: %v", deterministicID, err)
	}
	if info.State != asynq.TaskStatePending {
		t.Fatalf("task state = %s, want pending", info.State)
	}
	if env.countPendingByRequestID("default", ridSerial) != 1 {
		t.Fatal("serial duplicate must leave exactly one pending task")
	}

	// Distinct request id, same name -> another task.
	ridOther := "integ-other-" + uuid.NewString()
	if _, err := svc.EnqueueTask(ctx, &service.EnqueueExampleTaskReq{Name: "integ-demo", RequestID: ridOther}); err != nil {
		t.Fatalf("distinct request submit: %v", err)
	}
	if env.countPendingByRequestID("default", ridOther) != 1 {
		t.Fatal("distinct request id must produce its own task")
	}

	// Concurrent same request id -> exactly one task.
	ridConcurrent := "integ-concurrent-" + uuid.NewString()
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	results := make(chan *service.EnqueueExampleTaskRes, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := svc.EnqueueTask(ctx, &service.EnqueueExampleTaskReq{Name: "integ-demo", RequestID: ridConcurrent})
			if err != nil {
				errs <- err
				return
			}
			results <- res
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	close(results)
	for err := range errs {
		t.Fatalf("concurrent submit error: %v", err)
	}
	var want *service.EnqueueExampleTaskRes
	for res := range results {
		if want == nil {
			want = res
		} else if *res != *want {
			t.Fatalf("concurrent result mismatch: %+v vs %+v", *res, *want)
		}
	}
	if env.countPendingByRequestID("default", ridConcurrent) != 1 {
		t.Fatal("concurrent submissions must produce exactly one pending task")
	}

	// Queue-layer guard: re-enqueueing the deterministic TaskID conflicts.
	dupTask, err := task.NewExampleTaskWithRequestID("integ-demo", ridConcurrent, "")
	if err != nil {
		t.Fatalf("build dup task: %v", err)
	}
	_, err = env.asynqCli.EnqueueContext(ctx, dupTask, asynq.TaskID(idempotency.TaskIDFor(ridConcurrent)))
	if !errors.Is(err, asynq.ErrTaskIDConflict) {
		t.Fatalf("expected ErrTaskIDConflict, got %v", err)
	}
}

// A4 against real Redis: a failed delivery (unreachable queue) releases the
// request id; after the queue is reachable again the same id succeeds and a
// task exists.
func TestIntegrationFailureThenRetryReusesRequestID(t *testing.T) {
	env := newIntegrationEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	rid := "integ-retry-" + uuid.NewString()

	// Queue pointing at a closed local port -> enqueue fails.
	badClient := asynq.NewClient(asynq.RedisClientOpt{Addr: "127.0.0.1:1", DB: env.queueDB})
	t.Cleanup(func() { _ = badClient.Close() })
	badQueue := taskqueue.NewQueue(badClient)
	badSvc := env.newService(badQueue)

	_, err := badSvc.EnqueueTask(ctx, &service.EnqueueExampleTaskReq{Name: "integ-retry", RequestID: rid})
	if err == nil {
		t.Fatal("expected first submission against unreachable queue to fail")
	}
	// The claim must have been released so the id is reusable.
	rec, err := env.idemStore.Get(ctx, rid)
	if err != nil {
		t.Fatalf("get released record: %v", err)
	}
	if rec != nil {
		t.Fatalf("claim not released after failure: %+v", rec)
	}

	// Recovered queue: same request id succeeds.
	goodSvc := env.newService(env.realQueue())
	res, err := goodSvc.EnqueueTask(context.Background(), &service.EnqueueExampleTaskReq{Name: "integ-retry", RequestID: rid})
	if err != nil {
		t.Fatalf("retry after recovery: %v", err)
	}
	if !res.Queued {
		t.Fatal("expected queued result on retry")
	}
	info, err := env.inspector.GetTaskInfo("default", idempotency.TaskIDFor(rid))
	if err != nil {
		t.Fatalf("inspect retried task: %v", err)
	}
	if info.State != asynq.TaskStatePending {
		t.Fatalf("retried task state = %s, want pending", info.State)
	}
}

// A7 against real Redis + a real asynq worker: two distinct queue messages
// carrying the same request_id (a duplicate delivery) trigger the business
// effect exactly once thanks to the Redis marker.
func TestIntegrationWorkerDeduplicatesDuplicateDelivery(t *testing.T) {
	env := newIntegrationEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	queueName := "integration-idem-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	t.Cleanup(func() {
		if err := env.inspector.DeleteQueue(queueName, true); err != nil && !errors.Is(err, asynq.ErrQueueNotFound) {
			t.Errorf("delete integration queue: %v", err)
		}
	})

	var effectCalls atomic.Int64
	deps := &worker.Deps{
		Dedup: env.idemStore,
		ExampleEffect: func(_ context.Context, p task.ExamplePayload) error {
			effectCalls.Add(1)
			t.Logf("example business effect executed: request_id=%s name=%s", p.RequestID, p.Name)
			return nil
		},
	}
	mux := asynq.NewServeMux()
	worker.RegisterHandlers(mux, deps)

	srv := asynq.NewServer(env.queueOpt, asynq.Config{
		Concurrency: 4,
		Queues:      map[string]int{queueName: 1},
	})
	// Use Start (non-blocking) + Shutdown in cleanup; Server.Run blocks waiting
	// for an OS signal and would not return from a test-driven Shutdown.
	if err := srv.Start(mux); err != nil {
		t.Fatalf("start integration worker: %v", err)
	}
	t.Cleanup(func() { srv.Shutdown() })

	rid := "integ-worker-dup-" + uuid.NewString()
	tk1, err := task.NewExampleTaskWithRequestID("integ-worker", rid, "integ-trace")
	if err != nil {
		t.Fatalf("task1: %v", err)
	}
	tk2, err := task.NewExampleTaskWithRequestID("integ-worker", rid, "integ-trace")
	if err != nil {
		t.Fatalf("task2: %v", err)
	}
	id1 := "dup-a-" + uuid.NewString()
	id2 := "dup-b-" + uuid.NewString()
	if _, err := env.asynqCli.EnqueueContext(ctx, tk1, asynq.Queue(queueName), asynq.TaskID(id1)); err != nil {
		t.Fatalf("enqueue dup1: %v", err)
	}
	if _, err := env.asynqCli.EnqueueContext(ctx, tk2, asynq.Queue(queueName), asynq.TaskID(id2)); err != nil {
		t.Fatalf("enqueue dup2: %v", err)
	}

	// Wait until both messages have been processed and removed from the queue.
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		_, err1 := env.inspector.GetTaskInfo(queueName, id1)
		_, err2 := env.inspector.GetTaskInfo(queueName, id2)
		if errors.Is(err1, asynq.ErrTaskNotFound) && errors.Is(err2, asynq.ErrTaskNotFound) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	// Give any late duplicate handler a moment to run its marker check.
	time.Sleep(1 * time.Second)

	if got := effectCalls.Load(); got != 1 {
		t.Fatalf("business effect executed %d times for one request_id, want 1", got)
	}
}
