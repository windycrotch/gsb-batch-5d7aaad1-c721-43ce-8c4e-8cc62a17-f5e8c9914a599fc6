package node

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"imece/internal/proto"
)

// waitFor polls cond in real time; the test clock is frozen, so a worker
// never asks for its result by itself while this waits.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func submitOne(t *testing.T, owner, worker *live, id string) {
	t.Helper()
	post(t, owner, proto.TaskSpec{ID: id, Title: id})
	if j := next(t, worker); j == nil || j.Grant.Task.ID != id {
		t.Fatalf("job: %+v", j)
	}
	done, err := worker.Submit(context.Background(), owner.Key(), id, Result{Summary: "done"})
	if err != nil || done.Status != JobDelivered {
		t.Fatalf("submit: %+v %v", done, err)
	}
}

func TestTheOwnersDecisionReachesTheWorkerAtOnce(t *testing.T) {
	nw := newNetwork(t)
	owner := nw.join("owner")
	worker := nw.join("worker", owner)

	submitOne(t, owner, worker, "t1")
	if _, err := owner.Accept("t1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the pushed receipt", func() bool { return jobStatus(t, worker, "t1") == JobAccepted })
	if rs, _ := worker.Receipts(); len(rs) != 1 {
		t.Fatalf("worker receipts: %+v", rs)
	}

	submitOne(t, owner, worker, "t2")
	if err := owner.Reject("t2", "needs a table"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the pushed rejection", func() bool { return jobStatus(t, worker, "t2") == JobRejected })
	js, _ := worker.jobs(`task_id=?`, "t2")
	if js[0].Feedback != "needs a table" {
		t.Fatalf("feedback: %q", js[0].Feedback)
	}
}

func TestAWorkerThatCannotBeDialledStillGetsItsReceipt(t *testing.T) {
	nw := newNetwork(t)
	owner := nw.join("owner")
	worker := nw.join("worker", owner)
	submitOne(t, owner, worker, "t1")

	worker.stop() // the owner cannot reach it any more
	if _, err := owner.Accept("t1"); err != nil {
		t.Fatalf("accept must not depend on the push: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if got := jobStatus(t, worker, "t1"); got != JobDelivered {
		t.Fatalf("job before the worker asks: %s", got)
	}
	nw.clock.add(time.Hour)
	worker.Flush(context.Background())
	if got := jobStatus(t, worker, "t1"); got != JobAccepted {
		t.Fatalf("job after the worker asked: %s", got)
	}
}

func TestOnlyTheOwnerIsHeardAboutAJob(t *testing.T) {
	nw := newNetwork(t)
	owner := nw.join("owner")
	worker := nw.join("worker", owner)
	other := nw.join("other", owner, worker)
	submitOne(t, owner, worker, "t1")
	ctx := context.Background()

	push := proto.ResultPush{TaskID: "t1", Attempt: 1, ResultResponse: proto.ResultResponse{Status: proto.ResultRejected, Feedback: "forged"}}
	var remote *RemoteError
	if err := other.call(ctx, worker.Key(), http.MethodPost, "/v1/result", push, nil); !errors.As(err, &remote) || remote.Status != http.StatusNotFound {
		t.Fatalf("another member's push: %v, want 404", err)
	}
	push.ResultResponse = proto.ResultResponse{Status: proto.ResultAccepted}
	if err := owner.call(ctx, worker.Key(), http.MethodPost, "/v1/result", push, nil); !errors.As(err, &remote) || remote.Status != http.StatusBadRequest {
		t.Fatalf("an acceptance without a receipt: %v, want 400", err)
	}
	push.ResultResponse = proto.ResultResponse{Status: proto.ResultRejected, Feedback: "old"}
	push.Attempt = 7
	if err := owner.call(ctx, worker.Key(), http.MethodPost, "/v1/result", push, nil); err != nil {
		t.Fatalf("a push about another attempt is acknowledged: %v", err)
	}
	if got := jobStatus(t, worker, "t1"); got != JobDelivered {
		t.Fatalf("the job after refused pushes: %s", got)
	}
}
