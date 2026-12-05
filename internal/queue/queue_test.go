package queue

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"imece/internal/identity"
	"imece/internal/proto"
	"imece/internal/store"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixture struct {
	q     *Queue
	owner *identity.Key
	clock *clock
}

func setup(t *testing.T) fixture {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "node.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	owner := newKey(t)
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	return fixture{q: New(db, owner, c.now, 10*time.Minute), owner: owner, clock: c}
}

func newKey(t *testing.T) *identity.Key {
	t.Helper()
	k, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func post(t *testing.T, q *Queue, n NewTask) Task {
	t.Helper()
	task, err := q.Post(n)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func claim(t *testing.T, q *Queue, worker *identity.Key, tags ...string) *proto.Grant {
	t.Helper()
	env, err := q.Claim(worker.Public(), tags, nil)
	if err != nil {
		t.Fatal(err)
	}
	if env == nil {
		return nil
	}
	var g proto.Grant
	if err := env.Open(proto.TypeGrant, &g); err != nil {
		t.Fatal(err)
	}
	return &g
}

func submission(t *testing.T, f fixture, worker *identity.Key, g *proto.Grant, summary string) identity.Envelope {
	t.Helper()
	env, err := worker.Seal(proto.TypeSubmission, proto.Submission{
		V: 1, TaskID: g.Task.ID, Attempt: g.Attempt, OwnerKey: f.owner.Public(), WorkerKey: worker.Public(),
		Summary: summary, ClaimedAt: g.ClaimedAt, SubmittedAt: f.clock.now().Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func TestATaskGoesToOneWorkerOnly(t *testing.T) {
	f := setup(t)
	post(t, f.q, NewTask{TaskSpec: proto.TaskSpec{ID: "a", Title: "one"}})
	workers := make([]*identity.Key, 8)
	for i := range workers {
		workers[i] = newKey(t)
	}
	var wg sync.WaitGroup
	got := make(chan identity.PublicKey, len(workers))
	for _, w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if env, err := f.q.Claim(w.Public(), nil, nil); err == nil && env != nil {
				got <- w.Public()
			}
		}()
	}
	wg.Wait()
	if len(got) != 1 {
		t.Fatalf("%d workers were granted the task, want 1", len(got))
	}
}

func TestClaimOrderTagsAndDependencies(t *testing.T) {
	f := setup(t)
	post(t, f.q, NewTask{TaskSpec: proto.TaskSpec{ID: "low", Title: "low"}})
	post(t, f.q, NewTask{TaskSpec: proto.TaskSpec{ID: "tagged", Title: "tagged", Tags: []string{"gpu"}}, Priority: 9})
	post(t, f.q, NewTask{TaskSpec: proto.TaskSpec{ID: "high", Title: "high"}, Priority: 5})
	post(t, f.q, NewTask{TaskSpec: proto.TaskSpec{ID: "later", Title: "later"}, Priority: 7, Deps: []string{"high"}})

	w := newKey(t)
	g := claim(t, f.q, w)
	if g == nil || g.Task.ID != "high" {
		t.Fatalf("first claim got %+v, want the highest task this worker can do", g)
	}
	if again := claim(t, f.q, w); again == nil || again.Task.ID != "high" || again.Attempt != g.Attempt {
		t.Fatalf("a worker that holds a task must get the same grant back, got %+v", again)
	}
	if status, err := f.q.Submit(submission(t, f, w, g, "done")); err != nil || status != proto.ResultSubmitted {
		t.Fatalf("submit: %v %v", status, err)
	}
	if next := claim(t, f.q, w); next == nil || next.Task.ID != "low" {
		t.Fatalf("got %+v: a task whose dependency is not accepted must wait", next)
	}
	if _, err := f.q.Accept("high"); err != nil {
		t.Fatal(err)
	}
	if next := claim(t, f.q, newKey(t)); next == nil || next.Task.ID != "later" {
		t.Fatalf("got %+v, want the task whose dependency was accepted", next)
	}
	if next := claim(t, f.q, newKey(t), "gpu"); next == nil || next.Task.ID != "tagged" {
		t.Fatalf("got %+v, want the tagged task for the tagged worker", next)
	}
}

func TestExpiredLeaseAndStaleResult(t *testing.T) {
	f := setup(t)
	post(t, f.q, NewTask{TaskSpec: proto.TaskSpec{ID: "a", Title: "one"}})
	first, second := newKey(t), newKey(t)
	g1 := claim(t, f.q, first)

	f.clock.add(11 * time.Minute)
	// The lease ran out: the attempt is over even though nobody else took
	// the task. Its heartbeat is stale, and a late result is kept aside.
	if _, err := f.q.Heartbeat(first.Public(), "a", g1.Attempt, "still here"); !errors.Is(err, ErrStale) {
		t.Fatalf("late heartbeat of an untaken task: %v, want ErrStale", err)
	}
	late := submission(t, f, first, g1, "late result")
	for range 2 { // a repeated delivery is kept once
		if status, err := f.q.Submit(late); err != nil || status != proto.ResultStale {
			t.Fatalf("late submit: %v %v, want stale", status, err)
		}
	}
	if task, _ := f.q.Get("a"); task.Status != Open || task.ClaimedBy != first.Public() || task.Submission != nil {
		t.Fatalf("the late result changed the task: %+v", task)
	}
	stale, err := f.q.StaleResults("a")
	if err != nil || len(stale) != 1 || stale[0].Worker != first.Public() {
		t.Fatalf("stale results: %+v %v", stale, err)
	}

	// Another worker takes the task: its attempt moves on, and the late
	// holder is told so.
	g2 := claim(t, f.q, second)
	if g2 == nil || g2.Attempt != g1.Attempt+1 {
		t.Fatalf("second claim got %+v, want attempt %d", g2, g1.Attempt+1)
	}
	if _, err := f.q.Heartbeat(first.Public(), "a", g1.Attempt, ""); !errors.Is(err, ErrStale) {
		t.Fatalf("heartbeat of a taken task: %v, want ErrStale", err)
	}

	// The owner may still use the kept result.
	if err := f.q.AdoptStale(stale[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.q.Heartbeat(second.Public(), "a", g2.Attempt, ""); !errors.Is(err, ErrStale) {
		t.Fatalf("the worker that lost the task: %v, want ErrStale", err)
	}
	if task, _ := f.q.Get("a"); task.Status != Submitted || task.Submission == nil {
		t.Fatalf("the adopted result must be the task's submission: %+v", task)
	}
	if again, _ := f.q.StaleResults("a"); len(again) != 0 {
		t.Fatalf("the adopted result must not still be offered: %+v", again)
	}
	receipt, err := f.q.Accept("a")
	if err != nil {
		t.Fatal(err)
	}
	if _, s, err := proto.OpenReceipt(receipt); err != nil || s.WorkerKey != first.Public() {
		t.Fatalf("receipt: %+v %v", s, err)
	}
}

func TestAcceptRejectAndReceipt(t *testing.T) {
	f := setup(t)
	post(t, f.q, NewTask{TaskSpec: proto.TaskSpec{ID: "a", Title: "one", Size: 3}})
	w := newKey(t)
	g := claim(t, f.q, w)
	sub := submission(t, f, w, g, "first try")
	if _, err := f.q.Accept("a"); !errors.Is(err, ErrState) {
		t.Fatalf("accept before a result: %v, want ErrState", err)
	}
	if _, err := f.q.Submit(sub); err != nil {
		t.Fatal(err)
	}
	if err := f.q.Reject("a", "tests are missing"); err != nil {
		t.Fatal(err)
	}
	if res, err := f.q.Result(w.Public(), "a"); err != nil || res.Status != proto.ResultRejected || res.Feedback != "tests are missing" {
		t.Fatalf("result after reject: %+v %v", res, err)
	}
	g2 := claim(t, f.q, w)
	if g2 == nil || g2.Attempt != 2 || g2.Task.Feedback != "tests are missing" {
		t.Fatalf("grant after reject: %+v", g2)
	}
	sub2 := submission(t, f, w, g2, "with tests")
	if _, err := f.q.Submit(sub2); err != nil {
		t.Fatal(err)
	}
	receipt, err := f.q.Accept("a")
	if err != nil {
		t.Fatal(err)
	}
	r, s, err := proto.OpenReceipt(receipt)
	if err != nil || s.Summary != "with tests" || r.Size != 3 || receipt.Key != f.owner.Public() {
		t.Fatalf("receipt: %+v %+v %v", r, s, err)
	}
	if res, err := f.q.Result(w.Public(), "a"); err != nil || res.Status != proto.ResultAccepted || res.Receipt == nil {
		t.Fatalf("result after accept: %+v %v", res, err)
	}
	if status, err := f.q.Submit(sub2); err != nil || status != proto.ResultAccepted {
		t.Fatalf("repeated submit after accept: %v %v", status, err)
	}

	receipt.Payload = sub.Payload // a receipt that was tampered with
	if _, _, err := proto.OpenReceipt(receipt); !errors.Is(err, identity.ErrSignature) {
		t.Fatalf("tampered receipt: %v, want a signature error", err)
	}
}

func TestSubmissionMustBeTheWorkersOwn(t *testing.T) {
	f := setup(t)
	post(t, f.q, NewTask{TaskSpec: proto.TaskSpec{ID: "a", Title: "one"}})
	w, other := newKey(t), newKey(t)
	g := claim(t, f.q, w)
	forged, err := other.Seal(proto.TypeSubmission, proto.Submission{
		V: 1, TaskID: "a", Attempt: g.Attempt, OwnerKey: f.owner.Public(), WorkerKey: w.Public(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.q.Submit(forged); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a submission signed by another key: %v, want ErrInvalid", err)
	}
}

func TestBlockReopenAndSubtaskDepth(t *testing.T) {
	f := setup(t)
	post(t, f.q, NewTask{TaskSpec: proto.TaskSpec{ID: "a", Title: "one", Body: "do it"}})
	w := newKey(t)
	g := claim(t, f.q, w)
	if err := f.q.Block(w.Public(), "a", g.Attempt, "which branch?"); err != nil {
		t.Fatal(err)
	}
	if claim(t, f.q, newKey(t)) != nil {
		t.Fatal("a blocked task was handed out")
	}
	body := "do it on main"
	if err := f.q.Reopen("a", &body); err != nil {
		t.Fatal(err)
	}
	if g2 := claim(t, f.q, w); g2 == nil || g2.Task.Body != body || g2.Attempt != 2 {
		t.Fatalf("grant after reopen: %+v", g2)
	}

	parent := &proto.Parent{OwnerKey: newKey(t).Public(), TaskID: "p"}
	if _, err := f.q.Post(NewTask{TaskSpec: proto.TaskSpec{Title: "deep", Parent: parent, Depth: proto.MaxDepth + 1}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a subtask past the depth limit: %v, want ErrInvalid", err)
	}
	if _, err := f.q.Post(NewTask{TaskSpec: proto.TaskSpec{Title: "sub", Parent: parent, Depth: proto.MaxDepth}}); err != nil {
		t.Fatal(err)
	}
}

func TestTaskIDsAreSafeNames(t *testing.T) {
	f := setup(t)
	for _, id := range []string{"a", "T-1_x.y", "..a", "a..", "0123456789012345678901234567890123456789012345678901234567890123"} {
		if _, err := f.q.Post(NewTask{TaskSpec: proto.TaskSpec{ID: id, Title: "ok"}}); err != nil {
			t.Errorf("%q refused: %v", id, err)
		}
	}
	for _, id := range []string{".", "..", "a/b", "a\\b", "a b", "ü", "a:b", "a\x00", "a\n", "01234567890123456789012345678901234567890123456789012345678901234"} {
		if _, err := f.q.Post(NewTask{TaskSpec: proto.TaskSpec{ID: id, Title: "bad"}}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q accepted: %v", id, err)
		}
	}
	if task := post(t, f.q, NewTask{TaskSpec: proto.TaskSpec{Title: "generated"}}); !validID.MatchString(task.ID) {
		t.Errorf("generated ID %q", task.ID)
	}
}

func TestHeldByListsWhatAWorkerStillHolds(t *testing.T) {
	f := setup(t)
	post(t, f.q, NewTask{TaskSpec: proto.TaskSpec{ID: "a", Title: "one"}})
	worker := newKey(t)
	if held, err := f.q.HeldBy(worker.Public()); err != nil || len(held) != 0 {
		t.Fatalf("before a claim: %v %v", held, err)
	}
	g := claim(t, f.q, worker)
	if held, _ := f.q.HeldBy(worker.Public()); len(held) != 1 || held[0].ID != "a" {
		t.Fatalf("running: %+v", held)
	}
	if held, _ := f.q.HeldBy(newKey(t).Public()); len(held) != 0 {
		t.Fatalf("another worker holds: %+v", held)
	}
	f.clock.add(11 * time.Minute)
	if _, err := f.q.Claim(newKey(t).Public(), nil, nil); err != nil { // lets the lease expire; the task goes to a new holder
		t.Fatal(err)
	}
	if held, _ := f.q.HeldBy(worker.Public()); len(held) != 0 {
		t.Fatalf("after the task was given away: %+v (attempt %d)", held, g.Attempt)
	}
}

// A released task does not go back to the worker that released it; the next
// worker and the owner see the reason; at MaxReleases the task is blocked;
// a reopen lets every worker take it again.
func TestReleaseNeedsAnotherWorkerAndStopsAtTheLimit(t *testing.T) {
	f := setup(t)
	post(t, f.q, NewTask{TaskSpec: proto.TaskSpec{ID: "r", Title: "needs a repo"}})
	workers := make([]*identity.Key, MaxReleases+1)
	for i := range workers {
		workers[i] = newKey(t)
	}
	for i := 0; i < MaxReleases; i++ {
		w := workers[i]
		g := claim(t, f.q, w)
		if g == nil {
			t.Fatalf("worker %d got no task", i)
		}
		if len(g.Task.Released) != i {
			t.Fatalf("worker %d sees %d release reasons, want %d: %v", i, len(g.Task.Released), i, g.Task.Released)
		}
		if i > 0 && g.Task.Released[0] != "no html repo 0" {
			t.Fatalf("the reason of the first worker: %v", g.Task.Released)
		}
		if err := f.q.Release(w.Public(), "r", g.Attempt, fmt.Sprintf("no html repo %d", i)); err != nil {
			t.Fatal(err)
		}
		if again := claim(t, f.q, w); again != nil {
			t.Fatalf("worker %d got the task it released again", i)
		}
		task, _ := f.q.Get("r")
		if len(task.Releases) != i+1 || task.Releases[i].Worker != w.Public() || task.Releases[i].Reason != fmt.Sprintf("no html repo %d", i) {
			t.Fatalf("the owner's view of the releases: %+v", task.Releases)
		}
	}
	task, _ := f.q.Get("r")
	if task.Status != Blocked || !strings.Contains(task.Question, "no html repo 0") || !strings.Contains(task.Question, fmt.Sprintf("%d workers released", MaxReleases)) {
		t.Fatalf("at the limit: %s %q", task.Status, task.Question)
	}
	if g := claim(t, f.q, workers[MaxReleases]); g != nil {
		t.Fatal("a blocked task was given out")
	}
	body := "now with the repo"
	if err := f.q.Reopen("r", &body); err != nil {
		t.Fatal(err)
	}
	g := claim(t, f.q, workers[0])
	if g == nil || len(g.Task.Released) != 0 {
		t.Fatalf("after a reopen the first worker may take the task again, with no old reasons: %+v", g)
	}
}

// A repeated delivery of one result is kept once, and an adopted result is
// not offered again: the task keeps one current result throughout.
func TestOneCurrentResultAndOneKeptCopy(t *testing.T) {
	f := setup(t)
	post(t, f.q, NewTask{TaskSpec: proto.TaskSpec{ID: "a", Title: "one"}})
	first, second := newKey(t), newKey(t)
	g1 := claim(t, f.q, first)
	f.clock.add(11 * time.Minute)

	late := submission(t, f, first, g1, "late")
	for range 3 {
		if status, err := f.q.Submit(late); err != nil || status != proto.ResultStale {
			t.Fatalf("late submit: %v %v", status, err)
		}
	}
	if stale, _ := f.q.StaleResults("a"); len(stale) != 1 {
		t.Fatalf("a repeated delivery made %d copies", len(stale))
	}
	if task, _ := f.q.Get("a"); task.Submission != nil {
		t.Fatalf("a stale result became current: %+v", task)
	}

	g2 := claim(t, f.q, second)
	if g2 == nil || g2.Attempt != 2 {
		t.Fatalf("second claim: %+v", g2)
	}
	if task, _ := f.q.Get("a"); task.Status != Running || task.Submission != nil || task.ClaimedBy != second.Public() {
		t.Fatalf("the task has more than one current result: %+v", task)
	}
	stale, _ := f.q.StaleResults("a")
	if len(stale) != 1 {
		t.Fatalf("stale results: %+v", stale)
	}
	if err := f.q.AdoptStale(stale[0].ID); err != nil {
		t.Fatal(err)
	}
	// Adopting again is harmless and changes nothing.
	if err := f.q.AdoptStale(stale[0].ID); err != nil {
		t.Fatalf("a second adopt: %v", err)
	}
	task, _ := f.q.Get("a")
	if task.Status != Submitted || task.Submission == nil {
		t.Fatalf("after the adopt: %+v", task)
	}
	if again, _ := f.q.StaleResults("a"); len(again) != 0 {
		t.Fatalf("the adopted result is offered again: %+v", again)
	}
}

// A rejected result is kept with the stale ones, marked rejected, so its
// worker learns it was rejected; the next worker's result does not.
func TestRejectedResultIsKeptForItsWorker(t *testing.T) {
	f := setup(t)
	post(t, f.q, NewTask{TaskSpec: proto.TaskSpec{ID: "a", Title: "one"}})
	worker := newKey(t)
	g := claim(t, f.q, worker)
	if _, err := f.q.Submit(submission(t, f, worker, g, "first try")); err != nil {
		t.Fatal(err)
	}
	if err := f.q.Reject("a", "tests are missing"); err != nil {
		t.Fatal(err)
	}
	kept, _ := f.q.StaleResults("a")
	if len(kept) != 1 || kept[0].Verdict != VerdictRejected || kept[0].Attempt != g.Attempt {
		t.Fatalf("stale results after a reject: %+v", kept)
	}
	if res, err := f.q.Result(worker.Public(), "a"); err != nil || res.Status != proto.ResultRejected || res.Feedback != "tests are missing" {
		t.Fatalf("the rejected worker: %+v %v", res, err)
	}
}

// A lease that runs out is applied when the task is read, not only when a
// claim or a write comes: after a pause or a restart, reading the task shows
// it open, and a reopen is accepted. The old holder is told it is stale.
func TestALapsedLeaseIsAppliedOnRead(t *testing.T) {
	f := setup(t)
	post(t, f.q, NewTask{TaskSpec: proto.TaskSpec{ID: "a", Title: "one"}})
	w := newKey(t)
	g := claim(t, f.q, w)
	f.clock.add(11 * time.Minute)
	if task, _ := f.q.Get("a"); task.Status != Open || task.SubmittedAt == 0 {
		t.Fatalf("a task read after the lease ran out: %+v", task)
	}
	if _, err := f.q.Heartbeat(w.Public(), "a", g.Attempt, ""); !errors.Is(err, ErrStale) {
		t.Fatalf("heartbeat of a lapsed attempt: %v, want ErrStale", err)
	}
	if err := f.q.Block(w.Public(), "a", g.Attempt, "q"); !errors.Is(err, ErrStale) {
		t.Fatalf("block of a lapsed attempt: %v, want ErrStale", err)
	}
	if err := f.q.Release(w.Public(), "a", g.Attempt, "why"); !errors.Is(err, ErrStale) {
		t.Fatalf("release of a lapsed attempt: %v, want ErrStale", err)
	}
}

// Concurrent submissions of one attempt leave exactly one current result:
// the rest are the same submission and change nothing.
func TestConcurrentSubmissionsLeaveOneCurrentResult(t *testing.T) {
	f := setup(t)
	post(t, f.q, NewTask{TaskSpec: proto.TaskSpec{ID: "a", Title: "one"}})
	w := newKey(t)
	g := claim(t, f.q, w)
	sub := submission(t, f, w, g, "done")
	var wg sync.WaitGroup
	var mu sync.Mutex
	submitted := 0
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, err := f.q.Submit(sub)
			if err != nil {
				t.Error(err)
				return
			}
			if status == proto.ResultSubmitted {
				mu.Lock()
				submitted++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	task, _ := f.q.Get("a")
	if task.Status != Submitted || task.Submission == nil {
		t.Fatalf("after concurrent submissions: %+v", task)
	}
	if stale, _ := f.q.StaleResults("a"); len(stale) != 0 {
		t.Fatalf("the same submission was also kept stale: %+v", stale)
	}
	// Repeating the same submission is idempotent: each caller is told the
	// owner has the result, and no superseded copy is made.
	if submitted != 8 {
		t.Fatalf("%d submissions were told the result was taken, want all of them", submitted)
	}
}
