package scaler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/bigbadbyte/runbox/internal/ci"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/testutil"
)

func offer(owner, repo, run string) ci.Offer {
	return ci.Offer{Ref: run, Job: ci.Job{Owner: owner, Repository: repo, RunID: run,
		WorkflowRef: owner + "/" + repo + "/.github/workflows/ci.yml@refs/heads/main"}}
}

// A claim line from the hook: "job_claim <unix> <owner/repo> <run id>".
func TestParseClaim(t *testing.T) {
	c, ok := parseClaim("job_hook 1.5\njob_claim 1795344453.25 unusnullus/arx-messnenger 44907476304\n")
	if !ok || c.Owner != "unusnullus" || c.Repository != "arx-messnenger" || c.RunID != "44907476304" {
		t.Fatalf("got %+v %v", c, ok)
	}
	if c.At.Unix() != 1795344453 {
		t.Fatalf("time: %v", c.At)
	}
	for _, bad := range []string{
		"", "job_hook 1.0\n", "job_claim 1.0 unusnullus/arx 12 extra\n", "job_claim 1.0 noslash 12\n",
		"job_claim 1.0 a/b/c 12\n", "job_claim 1.0 ../x 12\n", "job_claim x a/b 12\n", "job_claim 1.0 a/b 1x\n",
	} {
		if c, ok := parseClaim(bad); ok {
			t.Errorf("%q: accepted %+v", bad, c)
		}
	}
	// the first claim counts (a later line cannot replace it)
	c, _ = parseClaim("job_claim 1.0 a/b 1\njob_claim 2.0 c/d 2\n")
	if c.Owner != "a" {
		t.Fatalf("first claim wins: %+v", c)
	}
}

// Offers: remembered when accepted, matched by owner/repo + run id, one claim
// per offer, forgotten when started or after a while.
func TestOfferBook(t *testing.T) {
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	var b offerBook
	b.add(now, offer("unusnullus", "arx-messnenger", "100"), offer("unusnullus", "arx-messnenger", "100"), offer("org", "other", "200"))
	c := jobClaim{Owner: "unusnullus", Repository: "arx-messnenger", RunID: "100"}
	j, one, ok := b.take(now, c)
	if !ok || !one || j.Repository != "arx-messnenger" || !strings.HasSuffix(j.WorkflowRef, "@refs/heads/main") {
		t.Fatalf("match: %+v %v %v", j, one, ok)
	}
	if _, _, ok := b.take(now, c); !ok {
		t.Fatal("two offers of one run: two claims match")
	}
	if _, _, ok := b.take(now, c); ok {
		t.Fatal("a third claim of that run has no offer left")
	}
	for _, wrong := range []jobClaim{
		{Owner: "unusnullus", Repository: "arx-messnenger", RunID: "999"}, // other run
		{Owner: "evil", Repository: "other", RunID: "200"},                // other repo, same run id
		{Owner: "ORG", Repository: "OTHER", RunID: "200"},                 // case-insensitive repo, still the right one
	} {
		j, _, ok := b.take(now, wrong)
		if wrong.Owner == "ORG" {
			if !ok || j.Owner != "org" {
				t.Fatalf("GitHub names are case-insensitive: %+v %v", j, ok)
			}
			continue
		}
		if ok {
			t.Fatalf("%+v matched %+v", wrong, j)
		}
	}
	// started offers leave the book, so a late claim cannot take them
	b.add(now, offer("a", "b", "300"))
	b.started(ci.Job{Owner: "a", Repository: "b", RunID: "300"})
	if _, _, ok := b.take(now, jobClaim{Owner: "a", Repository: "b", RunID: "300"}); ok {
		t.Fatal("an offer that started is gone")
	}
	// old offers expire
	b.add(now, offer("a", "b", "400"))
	if _, _, ok := b.take(now.Add(offerTTL+time.Second), jobClaim{Owner: "a", Repository: "b", RunID: "400"}); ok {
		t.Fatal("expired offer")
	}
	if n := b.len(); n != 0 {
		t.Fatalf("book empty after expiry, has %d", n)
	}
}

// What JobStarted says decides: same repo = confirmed, else mismatch.
func TestConfirmEarly(t *testing.T) {
	att := ci.Job{Owner: "unusnullus", Repository: "arx-messnenger"}
	if !sameRepo(att, ci.Job{Owner: "Unusnullus", Repository: "arx-messnenger"}) {
		t.Fatal("case-insensitive owner")
	}
	if sameRepo(att, ci.Job{Owner: "unusnullus", Repository: "other"}) {
		t.Fatal("other repo is a mismatch")
	}
}

// earlyScaler: one runner up with repo + workflow volumes, the offer of run
// 100 (org/app) accepted.
func earlyScaler(t *testing.T) (*Scaler, *testutil.Fake, *testutil.FakeMounter, runtime.RunnerSpec, string) {
	t.Helper()
	rt := testutil.NewFake()
	m := &testutil.FakeMounter{}
	base := t.TempDir()
	repo := &runtime.JobVolume{Kind: "repo", Base: base + "/repos", Mount: "/mnt/repo", M: m}
	wf := &runtime.JobVolume{Kind: "workflow", Base: base + "/workflows", Mount: "/mnt/workflow", M: m}
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 2, NamePrefix: "gha-ci-",
		MaxLifetime: time.Hour, IdleTimeout: time.Hour, JobVolumes: []*runtime.JobVolume{repo, wf}}, &fakePool{}, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	ctx := context.Background()
	msg := stats(1)
	msg.JobAvailableMessages = []*scaleset.JobAvailable{{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 7,
		OwnerName: "org", RepositoryName: "app", WorkflowRunID: 100, JobID: "j1",
		JobWorkflowRef: "org/app/.github/workflows/ci.yml@refs/heads/main"}}}
	if err := s.HandleEvent(ctx, ev(msg)); err != nil {
		t.Fatal(err)
	}
	sp := rt.Started[0]
	return s, rt, m, sp, base
}

func started(runner, owner, repo string) *scaleset.RunnerScaleSetMessage {
	m := stats(1)
	m.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: runner, JobMessageBase: scaleset.JobMessageBase{
		OwnerName: owner, RepositoryName: repo, WorkflowRunID: 100, JobID: "j1",
		JobWorkflowRef: owner + "/" + repo + "/.github/workflows/ci.yml@refs/heads/main"}}}
	return m
}

// A 1.x image writes /run/runbox-phases; it wins over a stale old file
// (images up to 0.23.0 write /run/gha-phases; the other tests use that).
func TestEarlyAttachReadsRunboxPhasesFirst(t *testing.T) {
	s, rt, m, sp, base := earlyScaler(t)
	rt.SetFile(rt.IDs()[0], "/run/gha-phases", "job_claim 1.0 other/repo 100\n")
	rt.SetFile(rt.IDs()[0], "/run/runbox-phases", "job_hook 1.0\njob_claim 1.0 org/app 100\n")
	s.checkClaims(context.Background())
	if got := m.AttachedSrc(sp.JobSlots[0].Slot); got != base+"/repos/org/app" {
		t.Fatalf("repo volume from the runbox phases file: %q", got)
	}
}

// A claim matching an accepted offer attaches the repo volume at once, and
// the workflow volume too (the run has one workflow here); the start message
// confirms both.
func TestEarlyAttachOnClaim(t *testing.T) {
	s, rt, m, sp, base := earlyScaler(t)
	ctx := context.Background()
	rt.SetFile(rt.IDs()[0], "/run/gha-phases", "job_hook 1.0\njob_claim 1.0 org/app 100\n")
	s.checkClaims(ctx)
	if got := m.AttachedSrc(sp.JobSlots[0].Slot); got != base+"/repos/org/app" {
		t.Fatalf("repo volume attached on the claim: %q", got)
	}
	if got := m.AttachedSrc(sp.JobSlots[1].Slot); got != base+"/workflows/org/app/ci" {
		t.Fatalf("one workflow in the run: workflow volume attached on the claim, got %q", got)
	}
	n := m.AttachCount()
	_ = s.HandleEvent(ctx, ev(started(sp.Name, "org", "app")))
	time.Sleep(50 * time.Millisecond)
	if m.AttachCount() != n {
		t.Fatal("confirmed: nothing attached twice")
	}
	if s.Count() != 1 {
		t.Fatal("confirmed: the runner keeps running")
	}
	if s.isEarly(sp.Name) {
		t.Fatal("confirmed early attach is forgotten")
	}
}

// A claim no accepted offer matches (another repo, another run) attaches
// nothing; the start message attaches as before.
func TestEarlyAttachNoOffer(t *testing.T) {
	s, rt, m, sp, base := earlyScaler(t)
	ctx := context.Background()
	for _, c := range []string{"job_claim 1.0 evil/other 100\n", "job_claim 1.0 org/app 999\n"} {
		rt.SetFile(rt.IDs()[0], "/run/gha-phases", c)
		s.forgetEarly(sp.Name)
		s.checkClaims(ctx)
		if got := m.AttachedSrc(sp.JobSlots[0].Slot); got != "" {
			t.Fatalf("%q attached %q", c, got)
		}
	}
	_ = s.HandleEvent(ctx, ev(started(sp.Name, "org", "app")))
	if got := waitAttached(m, sp.JobSlots[0].Slot); got != base+"/repos/org/app" {
		t.Fatalf("start message still attaches: %q", got)
	}
}

// The start message names another repository than the early attach: the
// runner is killed.
func TestEarlyAttachMismatchKills(t *testing.T) {
	s, rt, _, sp, _ := earlyScaler(t)
	ctx := context.Background()
	msg := stats(1)
	msg.JobAvailableMessages = []*scaleset.JobAvailable{{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 8,
		OwnerName: "org", RepositoryName: "other", WorkflowRunID: 100, JobID: "j2"}}}
	_ = s.HandleEvent(ctx, ev(msg))
	rt.SetFile(rt.IDs()[0], "/run/gha-phases", "job_claim 1.0 org/app 100\n")
	s.checkClaims(ctx)
	if !s.isEarly(sp.Name) {
		t.Fatal("claim for org/app run 100 attached early")
	}
	id := rt.IDs()[0]
	_ = s.HandleEvent(ctx, ev(started(sp.Name, "org", "other")))
	waitFor(t, func() bool { return removed(rt, id) }) // demand stays 1: a fresh runner may follow
}

// No start message within the deadline after an early attach: killed.
func TestEarlyAttachExpires(t *testing.T) {
	s, rt, m, sp, _ := earlyScaler(t)
	ctx := context.Background()
	now := time.Now()
	s.o.Now = func() time.Time { return now }
	rt.SetFile(rt.IDs()[0], "/run/gha-phases", "job_claim 1.0 org/app 100\n")
	s.checkClaims(ctx)
	if m.AttachedSrc(sp.JobSlots[0].Slot) == "" {
		t.Fatal("attached on the claim")
	}
	now = now.Add(claimDeadline - time.Second)
	s.expireEarly(ctx)
	if s.Count() != 1 {
		t.Fatal("still inside the deadline")
	}
	id := rt.IDs()[0]
	now = now.Add(2 * time.Second)
	s.expireEarly(ctx)
	waitFor(t, func() bool { return removed(rt, id) })
}

// Two claims for one offer: only the first gets it (one offer, one runner).
func TestEarlyAttachOneClaimPerOffer(t *testing.T) {
	s, rt, m, sp, _ := earlyScaler(t)
	ctx := context.Background()
	_ = s.HandleEvent(ctx, ev(stats(2))) // a second runner, no second offer
	if len(rt.Started) != 2 {
		t.Fatalf("want 2 runners, have %d", len(rt.Started))
	}
	for _, id := range rt.IDs() {
		rt.SetFile(id, "/run/gha-phases", "job_claim 1.0 org/app 100\n")
	}
	s.checkClaims(ctx)
	n := 0
	for _, r := range rt.Started {
		for _, js := range r.JobSlots {
			if js.Kind == "repo" && m.AttachedSrc(js.Slot) != "" {
				n++
			}
		}
	}
	_ = sp
	if n != 1 {
		t.Fatalf("one offer, %d early attaches", n)
	}
}

// Without a claim (old image, no identity script) nothing changes.
func TestEarlyAttachNoClaim(t *testing.T) {
	s, rt, m, sp, base := earlyScaler(t)
	ctx := context.Background()
	rt.SetFile(rt.IDs()[0], "/run/gha-phases", "job_hook 1.0\n")
	s.checkClaims(ctx)
	if m.AttachedSrc(sp.JobSlots[0].Slot) != "" || s.isEarly(sp.Name) {
		t.Fatal("no claim: no early attach")
	}
	_ = s.HandleEvent(ctx, ev(started(sp.Name, "org", "app")))
	if got := waitAttached(m, sp.JobSlots[0].Slot); got != base+"/repos/org/app" {
		t.Fatalf("start message attaches: %q", got)
	}
}

func removed(rt *testutil.Fake, id string) bool {
	for _, r := range rt.RemovedIDs() {
		if r == id {
			return true
		}
	}
	return false
}

// GitHub usually assigns a job to the scale set (JobAssigned) rather than
// offering it (JobAvailable). Such a job is matched the same way (found live:
// no JobAvailable at all on the arx scale sets).
func TestEarlyAttachOnAssignedJob(t *testing.T) {
	rt := testutil.NewFake()
	m := &testutil.FakeMounter{}
	base := t.TempDir()
	repo := &runtime.JobVolume{Kind: "repo", Base: base + "/repos", Mount: "/mnt/repo", M: m}
	s := New(Options{Profile: "default", ScaleSetName: "ci", MaxRunners: 2, NamePrefix: "gha-ci-",
		MaxLifetime: time.Hour, IdleTimeout: time.Hour, JobVolumes: []*runtime.JobVolume{repo}}, &fakePool{}, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	ctx := context.Background()
	msg := stats(1)
	msg.JobAssignedMessages = []*scaleset.JobAssigned{{JobMessageBase: scaleset.JobMessageBase{
		OwnerName: "org", RepositoryName: "app", WorkflowRunID: 100, JobID: "j1"}}}
	_ = s.HandleEvent(ctx, ev(msg))
	sp := rt.Started[0]
	rt.SetFile(rt.IDs()[0], "/run/gha-phases", "job_claim 1.0 org/app 100\n")
	s.checkClaims(ctx)
	if got := m.AttachedSrc(sp.JobSlots[0].Slot); got != base+"/repos/org/app" {
		t.Fatalf("assigned job: repo attached on the claim, got %q", got)
	}
}

// A run whose waiting jobs in this pool come from two workflows (a reusable
// workflow, say): a claim names the run, not the job, so the workflow volume
// waits for the start message; the repo volume is still attached early.
func TestEarlyAttachTwoWorkflowsWaits(t *testing.T) {
	s, rt, m, sp, base := earlyScaler(t)
	ctx := context.Background()
	msg := stats(1)
	msg.JobAssignedMessages = []*scaleset.JobAssigned{{JobMessageBase: scaleset.JobMessageBase{
		OwnerName: "org", RepositoryName: "app", WorkflowRunID: 100, JobID: "j2",
		JobWorkflowRef: "org/app/.github/workflows/lib.yml@refs/heads/main"}}}
	_ = s.HandleEvent(ctx, ev(msg))
	rt.SetFile(rt.IDs()[0], "/run/gha-phases", "job_claim 1.0 org/app 100\n")
	s.checkClaims(ctx)
	if got := m.AttachedSrc(sp.JobSlots[0].Slot); got != base+"/repos/org/app" {
		t.Fatalf("repo attached on the claim: %q", got)
	}
	if got := m.AttachedSrc(sp.JobSlots[1].Slot); got != "" {
		t.Fatalf("two workflows in the run: workflow waits, got %q", got)
	}
	_ = s.HandleEvent(ctx, ev(started(sp.Name, "org", "app")))
	if got := waitAttached(m, sp.JobSlots[1].Slot); got != base+"/workflows/org/app/ci" {
		t.Fatalf("workflow attached on the start message: %q", got)
	}
}

// The workflow attached on the claim is not the one the start message names
// (the run's other job, of another workflow, took the claimed offer): killed.
func TestEarlyAttachWorkflowMismatchKills(t *testing.T) {
	s, rt, _, sp, _ := earlyScaler(t)
	ctx := context.Background()
	rt.SetFile(rt.IDs()[0], "/run/gha-phases", "job_claim 1.0 org/app 100\n")
	s.checkClaims(ctx)
	id := rt.IDs()[0]
	m := started(sp.Name, "org", "app")
	m.JobStartedMessages[0].JobWorkflowRef = "org/app/.github/workflows/other.yml@refs/heads/main"
	_ = s.HandleEvent(ctx, ev(m))
	waitFor(t, func() bool { return removed(rt, id) })
}

// The book's view of a run's workflows: one workflow (any case) = known; two,
// or none usable = not known.
func TestOfferBookOneWorkflow(t *testing.T) {
	now := time.Now()
	wf := func(run, ref string) ci.Offer {
		return ci.Offer{Job: ci.Job{Owner: "o", Repository: "r", RunID: run, WorkflowRef: ref}}
	}
	c := func(run string) jobClaim { return jobClaim{Owner: "o", Repository: "r", RunID: run} }
	var b offerBook
	b.add(now, wf("1", "o/r/.github/workflows/ci.yml@x"), wf("1", "O/R/.github/workflows/CI.yml@y"),
		wf("2", "o/r/.github/workflows/ci.yml@x"), wf("2", "o/r/.github/workflows/lib.yml@x"),
		wf("3", "not a workflow ref"))
	if _, one, ok := b.take(now, c("1")); !ok || !one {
		t.Fatal("run 1: one workflow")
	}
	if _, one, ok := b.take(now, c("2")); !ok || one {
		t.Fatal("run 2: two workflows")
	}
	if _, one, ok := b.take(now, c("2")); !ok || !one {
		t.Fatal("run 2, last job left: its workflow is known")
	}
	if _, one, ok := b.take(now, c("3")); !ok || one {
		t.Fatal("run 3: no usable workflow")
	}
}

// Event handling holds opMu while it starts runners (a burst: ~0.8 s each);
// the claim watcher must not wait for it (found live: 30-job burst, claims
// handled only after 22 runner starts, up to 20 s late).
func TestWatchClaimsNotBlockedByEventHandling(t *testing.T) {
	s, rt, m, sp, base := earlyScaler(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.WatchClaims(ctx)
	s.opMu.Lock()
	defer s.opMu.Unlock()
	rt.SetFile(rt.IDs()[0], "/run/gha-phases", "job_claim 1.0 org/app 100\n")
	waitFor(t, func() bool { return m.AttachedSrc(sp.JobSlots[0].Slot) == base+"/repos/org/app" })
}
