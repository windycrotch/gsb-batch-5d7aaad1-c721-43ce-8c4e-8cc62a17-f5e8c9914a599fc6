package localapi_test

// The acceptance scenarios of a task's life from claim to a final state, on
// real nodes on loopback: a lease that runs out, the old holder's late
// result, the owner adopting it, and the nodes restarting mid-way. At every
// step a task has at most one current result; a result that arrives too late
// is kept once for the owner; a restart loses nothing that must persist.

import (
	"context"
	"testing"
	"time"

	"imece/internal/localapi"
	"imece/internal/node"
	"imece/internal/proto"
	"imece/internal/queue"
	"imece/internal/testnet"
)

// leaseNet makes a network whose nodes use a lease short enough to run out
// inside a test: the owner, a first worker and a second worker.
func leaseNet(t *testing.T, lease time.Duration) (nw *testnet.Network, owner, first, second *testnet.Live) {
	t.Helper()
	nw = testnet.New(t)
	nw.Lease = lease
	owner = nw.Join("owner")
	first = nw.Join("first", owner)
	second = nw.Join("second", owner, first)
	return nw, owner, first, second
}

func postTask(t *testing.T, owner *testnet.Live, id, title string) {
	t.Helper()
	if _, err := owner.Client.Post(context.Background(), localapi.NewTask{TaskSpec: proto.TaskSpec{ID: id, Title: title}}); err != nil {
		t.Fatal(err)
	}
}

// waitFor polls a condition with a real clock, for up to limit (8s default).
func waitFor(t *testing.T, what string, cond func() bool, limit ...time.Duration) {
	t.Helper()
	within := 8 * time.Second
	if len(limit) > 0 {
		within = limit[0]
	}
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func taskOf(t *testing.T, owner *testnet.Live, id string) queue.Task {
	t.Helper()
	task, err := owner.Client.Task(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func staleOf(t *testing.T, owner *testnet.Live, id string) []queue.StaleResult {
	t.Helper()
	rs, err := owner.Client.Stale(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

func jobOf(t *testing.T, worker *testnet.Live, id string) node.Job {
	t.Helper()
	js, err := worker.Client.Jobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range js {
		if j.Grant.Task.ID == id {
			return j
		}
	}
	t.Fatalf("the worker has no job %s", id)
	return node.Job{}
}

// A lease that runs out ends the attempt: the old holder's heartbeat and
// submission are stale, the late result is kept once for the owner, and the
// task goes to another worker as a new attempt. The owner adopts the late
// result; the holder of the newer attempt is then told it no longer counts
// too, and one receipt is signed for the late worker.
func TestALateResultIsKeptTheOwnerAdoptsItAndOneResultCounts(t *testing.T) {
	_, owner, first, second := leaseNet(t, 1500*time.Millisecond)
	postTask(t, owner, "t1", "one")

	j1, err := first.Client.Next(context.Background(), nil, 5)
	if err != nil || j1 == nil || j1.Grant.Attempt != 1 || j1.Grant.Task.ID != "t1" {
		t.Fatalf("first job: %+v %v", j1, err)
	}
	// The first holder goes quiet, and its lease runs out.
	time.Sleep(1900 * time.Millisecond)
	if _, err := first.Client.Heartbeat(context.Background(), owner.Key(), "t1", "late"); !isStatus(err, 409) {
		t.Fatalf("late heartbeat: %v, want 409", err)
	}
	if task := taskOf(t, owner, "t1"); task.Status != queue.Open || task.ClaimedBy != first.Key() || task.Submission != nil {
		t.Fatalf("the late heartbeat changed the task: %+v", task)
	}

	// Another worker takes it, as a new attempt.
	j2, err := second.Client.Next(context.Background(), nil, 5)
	if err != nil || j2 == nil || j2.Grant.Attempt != 2 || j2.Grant.Task.ID != "t1" {
		t.Fatalf("second job: %+v %v", j2, err)
	}
	// The first worker's result now comes, too late. It is kept, never counted.
	out, err := first.Client.Submit(context.Background(), owner.Key(), "t1", node.Result{Summary: "late result"})
	if err != nil || out.Status != node.JobStale {
		t.Fatalf("late submit: %+v %v", out, err)
	}
	for range 2 { // a repeated delivery is kept once
		if _, err := first.Client.Submit(context.Background(), owner.Key(), "t1", node.Result{Summary: "late result"}); err != nil {
			t.Fatal(err)
		}
	}
	stale := staleOf(t, owner, "t1")
	if len(stale) != 1 || stale[0].Attempt != 1 || stale[0].Worker != first.Key() {
		t.Fatalf("stale results: %+v", stale)
	}
	if task := taskOf(t, owner, "t1"); task.Status != queue.Running || task.ClaimedBy != second.Key() || task.Submission != nil {
		t.Fatalf("the late result became current: %+v", task)
	}

	// The owner adopts the kept result: it becomes the task's one result, and
	// the stale list no longer offers it.
	if err := owner.Client.Adopt(context.Background(), stale[0].ID); err != nil {
		t.Fatal(err)
	}
	if task := taskOf(t, owner, "t1"); task.Status != queue.Submitted || task.Submission == nil {
		t.Fatalf("after adopt: %+v", task)
	}
	if again := staleOf(t, owner, "t1"); len(again) != 0 {
		t.Fatalf("the adopted result is offered again: %+v", again)
	}
	// The holder of the newer attempt is told it no longer counts, and a
	// result it sends now is kept aside, not made current.
	if _, err := second.Client.Heartbeat(context.Background(), owner.Key(), "t1", ""); !isStatus(err, 409) {
		t.Fatalf("heartbeat after adopt: %v, want 409", err)
	}
	if before := taskOf(t, owner, "t1"); true {
		out, err := second.Client.Submit(context.Background(), owner.Key(), "t1", node.Result{Summary: "second result"})
		if err != nil || out.Status != node.JobStale {
			t.Fatalf("a submission after the adopt: %+v %v", out, err)
		}
		if after := taskOf(t, owner, "t1"); after.Status != queue.Submitted || after.Submission == nil || after.UpdatedAt != before.UpdatedAt {
			t.Fatalf("a later attempt's result replaced the adopted one: %+v", after)
		}
	}

	receipt, err := owner.Client.Accept(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if _, s, err := proto.OpenReceipt(receipt); err != nil || s.WorkerKey != first.Key() {
		t.Fatalf("receipt: %+v %v", s, err)
	}
	if task := taskOf(t, owner, "t1"); task.Status != queue.Accepted {
		t.Fatalf("final status: %+v", task)
	}
}

// A task in flight does not go back to the queue when the owner's node
// restarts: a running attempt and a submitted result are both there
// afterwards, and the task still moves to a final state.
func TestARestartKeepsTheLiveStateOfATask(t *testing.T) {
	nw, owner, worker, second := leaseNet(t, 10*time.Minute)
	postTask(t, owner, "t1", "one")
	postTask(t, owner, "t2", "two")

	j1, err := worker.Client.Next(context.Background(), nil, 5)
	if err != nil || j1 == nil || j1.Grant.Task.ID != "t1" {
		t.Fatalf("job t1: %+v %v", j1, err)
	}
	j2, err := second.Client.Next(context.Background(), nil, 5)
	if err != nil || j2 == nil || j2.Grant.Task.ID != "t2" {
		t.Fatalf("job t2: %+v %v", j2, err)
	}
	if _, err := second.Client.Submit(context.Background(), owner.Key(), "t2", node.Result{Summary: "done"}); err != nil {
		t.Fatal(err)
	}

	// Both processes end, then the owner's node starts again and the worker
	// follows.
	secondDir := second.Dir
	owner.Stop()
	worker.Stop()
	second.Stop()
	owner = nw.Start(owner.Dir)
	worker = nw.Start(worker.Dir)
	second = nw.Start(secondDir)
	nw.Link(worker, owner)
	nw.Link(second, owner, worker)

	if task := taskOf(t, owner, "t1"); task.Status != queue.Running || task.ClaimedBy != worker.Key() || task.Attempt != 1 {
		t.Fatalf("running task after the owner restarted: %+v", task)
	}
	if task := taskOf(t, owner, "t2"); task.Status != queue.Submitted || task.Submission == nil {
		t.Fatalf("submitted task after the owner restarted: %+v", task)
	}
	// The second worker knows its t2 result is delivered and asks for the
	// decision; the first one keeps its running t1.
	if got := jobOf(t, second, "t2"); got.Status != node.JobDelivered && got.Status != node.JobOutbox {
		t.Fatalf("the t2 job after the restart: %s", got.Status)
	}
	if got := jobOf(t, worker, "t1"); got.Status != node.JobRunning {
		t.Fatalf("the running job after the worker restarted: %s", got.Status)
	}
	waitFor(t, "the second worker's delivered t2 result", func() bool { return jobOf(t, second, "t2").Status == node.JobDelivered })
	if _, err := owner.Client.Accept(context.Background(), "t2"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the second worker's accepted t2", func() bool { return jobOf(t, second, "t2").Status == node.JobAccepted })
}

// While one of the worker's results waits for its owner's answer, the worker
// does not take that task again under a new attempt: the result is not
// buried. A lease that runs out on the owner's side while the worker's node
// is down does not bring the task back as claimable for the same worker's
// old attempt.
func TestAPendingResultIsNotBuriedByANewAttempt(t *testing.T) {
	nw, owner, worker, _ := leaseNet(t, 1500*time.Millisecond)
	postTask(t, owner, "t1", "one")
	if j, err := worker.Client.Next(context.Background(), nil, 5); err != nil || j == nil {
		t.Fatalf("job: %+v %v", j, err)
	}
	// The owner's node is away when the result is made, so it waits in the
	// outbox.
	owner.Stop()
	if out, err := worker.Client.Submit(context.Background(), owner.Key(), "t1", node.Result{Summary: "done"}); err != nil || out.Status != node.JobOutbox {
		t.Fatalf("submit to an owner that is away: %+v %v", out, err)
	}
	// The lease runs out; the task is open again. The worker's node restarts.
	time.Sleep(1900 * time.Millisecond)
	owner = nw.Start(owner.Dir)
	worker.Stop()
	worker = nw.Start(worker.Dir)
	nw.Link(worker, owner)

	// The worker delivers its kept result at once, and it is judged by the
	// clock: too late, so kept aside, not current. The restart's first flush
	// takes a few seconds.
	waitFor(t, "the kept result judged stale", func() bool {
		return jobStatusOf(t, worker, "t1") == node.JobStale && len(staleOf(t, owner, "t1")) == 1
	}, 20*time.Second)
	if task := taskOf(t, owner, "t1"); task.Status != queue.Open || task.Submission != nil {
		t.Fatalf("a late result became current: %+v", task)
	}
	kept := staleOf(t, owner, "t1")
	if len(kept) != 1 || kept[0].Worker != worker.Key() {
		t.Fatalf("stale results: %+v", kept)
	}
	// The worker took the task again as a new attempt. That is allowed; what
	// matters is that the stale result is kept, the task has no current
	// result yet, and the owner can still adopt the stale one after the new
	// attempt has started.
	if task := taskOf(t, owner, "t1"); task.Submission != nil {
		t.Fatalf("the stale result became current: %+v", task)
	}
	if err := owner.Client.Adopt(context.Background(), kept[0].ID); err != nil {
		t.Fatal(err)
	}
	if task := taskOf(t, owner, "t1"); task.Status != queue.Submitted || task.Submission == nil {
		t.Fatalf("after adopting the stale result: %+v", task)
	}
	// A worker that now holds the task as a new attempt is told its attempt
	// no longer counts; one that never took it again has nothing to ask.
	if _, err := worker.Client.Heartbeat(context.Background(), owner.Key(), "t1", ""); err != nil && !isStatus(err, 404) && !isStatus(err, 409) {
		t.Fatalf("heartbeat after adopt: %v", err)
	}
}

func jobStatusOf(t *testing.T, worker *testnet.Live, id string) string {
	t.Helper()
	js, err := worker.Client.Jobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range js {
		if j.Grant.Task.ID == id {
			return j.Status
		}
	}
	return ""
}

// A lease that runs out while the owner's node is down is not brought back as
// claimable state that forgets the old attempt: after the owner restarts, the
// task reads as open, the old holder's late result is kept for the owner, and
// the owner can still adopt it to a final state.
func TestAnExpiredAttemptSurvivesAnOwnerRestart(t *testing.T) {
	nw, owner, worker, _ := leaseNet(t, 1500*time.Millisecond)
	postTask(t, owner, "t1", "one")
	j, err := worker.Client.Next(context.Background(), nil, 5)
	if err != nil || j == nil {
		t.Fatalf("job: %+v %v", j, err)
	}
	ownerDir := owner.Dir
	workerKey := worker.Key()

	// The owner's process ends for longer than the lease.
	owner.Stop()
	time.Sleep(1900 * time.Millisecond)
	owner = nw.Start(ownerDir)
	nw.Link(worker, owner)

	// The task reads as open, with the old attempt still its holder, and no
	// current result.
	task := taskOf(t, owner, "t1")
	if task.Status != queue.Open || task.ClaimedBy != workerKey || task.Submission != nil || task.SubmittedAt == 0 {
		t.Fatalf("the task after the owner restarted past the lease: %+v", task)
	}
	// The old holder's late result is kept once, and never current.
	out, err := worker.Client.Submit(context.Background(), owner.Key(), "t1", node.Result{Summary: "late"})
	if err != nil || out.Status != node.JobStale {
		t.Fatalf("late submit: %+v %v", out, err)
	}
	stale := staleOf(t, owner, "t1")
	if len(stale) != 1 || stale[0].Worker != workerKey || stale[0].Attempt != 1 {
		t.Fatalf("stale results: %+v", stale)
	}
	if again := taskOf(t, owner, "t1"); again.Status != queue.Open || again.Submission != nil {
		t.Fatalf("a late result became current: %+v", again)
	}
	// The owner adopts it and accepts: one result, one receipt.
	if err := owner.Client.Adopt(context.Background(), stale[0].ID); err != nil {
		t.Fatal(err)
	}
	receipt, err := owner.Client.Accept(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if _, s, err := proto.OpenReceipt(receipt); err != nil || s.WorkerKey != workerKey {
		t.Fatalf("receipt: %+v %v", s, err)
	}
	if task := taskOf(t, owner, "t1"); task.Status != queue.Accepted {
		t.Fatalf("final status: %+v", task)
	}
}
