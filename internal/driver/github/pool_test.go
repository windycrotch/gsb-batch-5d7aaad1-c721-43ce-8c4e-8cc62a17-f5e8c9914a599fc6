package github

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/bigbadbyte/runbox/internal/ci"
)

func quietLog() *slog.Logger { return slog.New(slog.DiscardHandler) }

// openPool opens a pool through the registered driver against f.
func openPool(t *testing.T, f *fakeGitHub, spec ci.PoolSpec) *Pool {
	t.Helper()
	p, err := driver{}.Open(context.Background(), spec)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	pool := p.(*Pool)
	pool.WithLogger(quietLog())
	return pool
}

func TestDriverNameAndImage(t *testing.T) {
	d := driver{}
	if d.Name() != "github" || d.Image().Contract != "github/v1" {
		t.Fatalf("name=%q contract=%q", d.Name(), d.Image().Contract)
	}
}

func TestOpenDefaultGroupDoesNoGroupLookup(t *testing.T) {
	f := newFakeGitHub(t)
	for _, g := range []string{"", scaleset.DefaultRunnerGroup} {
		spec := f.spec()
		spec.Group = g
		p := openPool(t, f, spec)
		if p.groupID != 1 {
			t.Fatalf("group %q: id %d, want 1", g, p.groupID)
		}
	}
	if n := len(f.reqs()); n != 0 {
		t.Fatalf("Open with default group must not call GitHub, got %v", f.reqs())
	}
}

func TestOpenNamedGroup(t *testing.T) {
	f := newFakeGitHub(t)
	spec := f.spec()
	spec.Group = "ci"
	p := openPool(t, f, spec)
	if p.groupID != 7 {
		t.Fatalf("group id %d, want 7", p.groupID)
	}
	want := []string{
		"POST /api/v3/orgs/myorg/actions/runners/registration-token",
		"POST /api/v3/actions/runner-registration",
		"GET /_apis/runtime/runnergroups/",
	}
	if got := f.reqs(); !slices.Equal(got, want) {
		t.Fatalf("requests %v, want %v", got, want)
	}
}

func TestOpenUnknownGroup(t *testing.T) {
	f := newFakeGitHub(t)
	spec := f.spec()
	spec.Group = "nope"
	_, err := driver{}.Open(context.Background(), spec)
	if err == nil || !strings.Contains(err.Error(), `runner group "nope"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestOpenBadURL(t *testing.T) {
	spec := ci.PoolSpec{URL: "https://example.invalid/a/b/c", Credentials: ci.Credentials{Token: "x"}}
	if _, err := (driver{}).Open(context.Background(), spec); err == nil {
		t.Fatal("expected URL parse error")
	}
}

func TestOpenWithGitHubApp(t *testing.T) {
	f := newFakeGitHub(t)
	spec := f.spec()
	spec.Group = "ci"
	spec.Credentials = ci.Credentials{AppID: "Iv1.abc", InstallationID: 99, PrivateKey: testPrivateKeyPEM(t)}
	p := openPool(t, f, spec)
	if p.groupID != 7 {
		t.Fatalf("group id %d", p.groupID)
	}
	if f.count("POST /api/v3/app/installations/99/access_tokens") != 1 {
		t.Fatalf("expected installation token exchange, got %v", f.reqs())
	}
}

func TestOpenWithGitHubAppInvalidCredentials(t *testing.T) {
	spec := ci.PoolSpec{URL: "https://github.com/x", Credentials: ci.Credentials{AppID: "Iv1.abc"}}
	if _, err := (driver{}).Open(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "invalid credentials") {
		t.Fatalf("err = %v", err)
	}
}

func TestInfo(t *testing.T) {
	p := &Pool{spec: ci.PoolSpec{Name: "bbb"}}
	if info := p.Info(); info.Driver != Name || info.Name != "bbb" || info.ID != "" || info.Labels != nil {
		t.Fatalf("info before run: %+v", info)
	}
	p.set = &scaleset.RunnerScaleSet{ID: 12, Labels: []scaleset.Label{{Name: "a"}, {Name: "b"}}}
	if info := p.Info(); info.ID != "12" || !slices.Equal(info.Labels, []string{"a", "b"}) {
		t.Fatalf("info after run: %+v", info)
	}
}

func TestEnsureScaleSetCreatesWhenMissing(t *testing.T) {
	f := newFakeGitHub(t)
	p := openPool(t, f, f.spec())
	set, err := p.ensureScaleSet(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if set.Name != "bbb" || !slices.Equal(labelNames(set.Labels), []string{"self-hosted", "bbb-ci"}) {
		t.Fatalf("set %+v", set)
	}
	var stored scaleset.RunnerScaleSet
	f.do(func() { stored = *f.sets[set.ID] })
	if !stored.RunnerSetting.DisableUpdate || stored.RunnerGroupID != 1 {
		t.Fatalf("created with %+v", stored)
	}
	if f.count("POST "+setsPath) != 1 || f.count("GET "+setsPath+"/") != 1 {
		t.Fatalf("expected create + read back, got %v", f.reqs())
	}
}

func TestEnsureScaleSetReadBackDroppedLabels(t *testing.T) {
	f := newFakeGitHub(t)
	f.do(func() { f.dropLabels = []string{"bbb-ci"} })
	p := openPool(t, f, f.spec())
	set, err := p.ensureScaleSet(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The stored (read back) labels are returned, not what was requested.
	if !slices.Equal(labelNames(set.Labels), []string{"self-hosted"}) {
		t.Fatalf("labels %v", labelNames(set.Labels))
	}
}

func TestEnsureScaleSetUnchangedLabels(t *testing.T) {
	f := newFakeGitHub(t)
	existing := f.addSet("bbb", 1, []string{"BBB-CI", "Self-Hosted"}, nil)
	p := openPool(t, f, f.spec())
	set, err := p.ensureScaleSet(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if set.ID != existing.ID {
		t.Fatalf("id %d, want reuse of %d", set.ID, existing.ID)
	}
	if got := f.reqs(); f.count("POST "+setsPath) != 0 || f.count("DELETE ") != 0 || f.count("GET "+setsPath+"/") != 0 {
		t.Fatalf("unchanged labels must only look up the set: %v", got)
	}
}

func TestEnsureScaleSetRelabelRecreatesWhenIdle(t *testing.T) {
	f := newFakeGitHub(t)
	old := f.addSet("bbb", 1, []string{"self-hosted"}, &scaleset.RunnerScaleSetStatistic{})
	spec := f.spec()
	spec.LiveRunners = func(context.Context) (int, error) { return 0, nil }
	p := openPool(t, f, spec)
	set, err := p.ensureScaleSet(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if set.ID == old.ID {
		t.Fatal("expected a new scale set")
	}
	if f.hasSet(old.ID) {
		t.Fatal("old scale set not deleted")
	}
	if f.count("DELETE "+setsPath+"/") != 1 || f.count("POST "+setsPath) != 1 {
		t.Fatalf("requests %v", f.reqs())
	}
	if !slices.Equal(labelNames(set.Labels), spec.Labels) {
		t.Fatalf("labels %v", labelNames(set.Labels))
	}
}

func TestEnsureScaleSetRelabelKeepsBusySet(t *testing.T) {
	cases := map[string]struct {
		stats *scaleset.RunnerScaleSetStatistic
		live  func(context.Context) (int, error)
		want  string
	}{
		"registered runners": {stats: &scaleset.RunnerScaleSetStatistic{TotalRegisteredRunners: 2}, want: "2 runners still exist"},
		"busy runners":       {stats: &scaleset.RunnerScaleSetStatistic{TotalBusyRunners: 3, TotalRegisteredRunners: 1}, want: "3 runners still exist"},
		"live containers":    {live: func(context.Context) (int, error) { return 4, nil }, want: "4 runners still exist"},
		"live error":         {live: func(context.Context) (int, error) { return 0, errors.New("docker down") }, want: "list runner containers: docker down"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeGitHub(t)
			old := f.addSet("bbb", 1, []string{"old"}, tc.stats)
			spec := f.spec()
			spec.LiveRunners = tc.live
			p := openPool(t, f, spec)
			_, err := p.ensureScaleSet(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if !f.hasSet(old.ID) || f.count("DELETE ") != 0 {
				t.Fatal("busy scale set must be kept")
			}
		})
	}
}

func TestEnsureScaleSetErrors(t *testing.T) {
	cases := map[string]struct {
		existing bool
		fail     string
		want     string
	}{
		"lookup":      {fail: "GET " + setsPath, want: "get scale set"},
		"create":      {fail: "POST " + setsPath, want: "create scale set"},
		"read back":   {fail: "GET " + setsPath + "/101", want: "read back scale set"},
		"relabel del": {existing: true, fail: "DELETE " + setsPath + "/101", want: "delete scale set for relabel"},
		"recreate":    {existing: true, fail: "POST " + setsPath, want: "recreate scale set"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeGitHub(t)
			if tc.existing {
				f.addSet("bbb", 1, []string{"old"}, nil) // id 101
			}
			f.do(func() { f.fail[tc.fail] = 500 })
			p := openPool(t, f, f.spec())
			_, err := p.ensureScaleSet(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRegister(t *testing.T) {
	f := newFakeGitHub(t)
	p := openPool(t, f, f.spec())
	if _, err := p.Register(context.Background(), "r1"); err == nil || err.Error() != "scale set not ready" {
		t.Fatalf("before run: %v", err)
	}
	p.set = f.addSet("bbb", 1, nil, nil)
	reg, err := p.Register(context.Background(), "runner-1")
	if err != nil {
		t.Fatal(err)
	}
	if reg.ID != "4242" || reg.Env[EnvJITConfig] != "jit-for-runner-1" {
		t.Fatalf("registration %+v", reg)
	}
	if f.count("POST "+setsPath+"/101/generatejitconfig") != 1 {
		t.Fatalf("requests %v", f.reqs())
	}

	f.do(func() { f.jitNoRunner = true })
	if reg, err = p.Register(context.Background(), "runner-2"); err != nil || reg.ID != "" || reg.Env[EnvJITConfig] != "jit-for-runner-2" {
		t.Fatalf("no runner ref: %+v %v", reg, err)
	}

	f.do(func() { f.fail["POST "+setsPath+"/101/generatejitconfig"] = 400 })
	if _, err = p.Register(context.Background(), "runner-3"); !errors.Is(err, scaleset.BadRequestError) {
		t.Fatalf("err = %v", err)
	}
}

func TestRevoke(t *testing.T) {
	f := newFakeGitHub(t)
	p := openPool(t, f, f.spec())
	if err := p.Revoke(context.Background(), "x1"); err == nil || !strings.Contains(err.Error(), `bad runner id "x1"`) {
		t.Fatalf("bad id: %v", err)
	}
	if err := p.Revoke(context.Background(), "77"); err != nil {
		t.Fatal(err)
	}
	if f.count("DELETE /_apis/distributedtask/pools/0/agents/77") != 1 {
		t.Fatalf("requests %v", f.reqs())
	}
	f.do(func() { f.revokeMissing = true })
	if err := p.Revoke(context.Background(), "78"); err != nil {
		t.Fatalf("unknown runner must not be an error: %v", err)
	}
	f.do(func() { f.revokeMissing = false })
	f.do(func() { f.fail["DELETE /_apis/distributedtask/pools/0/agents/79"] = 500 })
	if err := p.Revoke(context.Background(), "79"); err == nil {
		t.Fatal("expected error")
	}
}

func TestDelete(t *testing.T) {
	f := newFakeGitHub(t)
	p := openPool(t, f, f.spec())
	if err := p.Delete(context.Background()); err != nil {
		t.Fatalf("missing set: %v", err)
	}
	if f.count("DELETE ") != 0 {
		t.Fatal("nothing to delete")
	}
	s := f.addSet("bbb", 1, []string{"x"}, nil)
	if err := p.Delete(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.hasSet(s.ID) {
		t.Fatal("scale set not deleted")
	}
	f.do(func() { f.fail["GET "+setsPath] = 500 })
	if err := p.Delete(context.Background()); err == nil {
		t.Fatal("expected lookup error")
	}
}

func TestAcceptWithoutSession(t *testing.T) {
	p := &Pool{}
	if err := p.Accept(context.Background(), []string{"1"}); err == nil || err.Error() != "no active session" {
		t.Fatalf("err = %v", err)
	}
}

func TestOpenSessionConflictRetry(t *testing.T) {
	f := newFakeGitHub(t)
	f.do(func() { f.conflicts = 2 })
	p := openPool(t, f, f.spec())
	set := f.addSet("bbb", 1, nil, nil)
	s, err := openSession(context.Background(), p.client, set.ID, "host/p1", quietLog())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(context.Background())
	if n := f.count("POST " + setsPath + "/101/sessions"); n != 3 {
		t.Fatalf("session creates %d, want 3", n)
	}
	if s.Session().OwnerName != "host/p1" {
		t.Fatalf("owner %q", s.Session().OwnerName)
	}
}

func TestOpenSessionConflictCancelled(t *testing.T) {
	f := newFakeGitHub(t)
	f.do(func() { f.conflicts = 1000 })
	sessionRetryDelay = time.Hour
	p := openPool(t, f, f.spec())
	set := f.addSet("bbb", 1, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for f.count("POST "+setsPath+"/101/sessions") == 0 {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	if _, err := openSession(ctx, p.client, set.ID, "o", quietLog()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestOpenSessionOtherError(t *testing.T) {
	f := newFakeGitHub(t)
	f.do(func() { f.fail["POST "+setsPath+"/101/sessions"] = 400 })
	p := openPool(t, f, f.spec())
	set := f.addSet("bbb", 1, nil, nil)
	_, err := openSession(context.Background(), p.client, set.ID, "o", quietLog())
	if err == nil || !strings.Contains(err.Error(), "open message session") || !errors.Is(err, scaleset.BadRequestError) {
		t.Fatalf("err = %v", err)
	}
	if n := f.count("POST " + setsPath + "/101/sessions"); n != 1 {
		t.Fatalf("non-conflict errors must not be retried, got %d attempts", n)
	}
}

// recHandler records events; on the first event with offers it accepts them
// through the pool and on the event satisfying stop it cancels the run.
type recHandler struct {
	mu     sync.Mutex
	events []ci.Event
	pool   *Pool
	stop   func(ci.Event) bool
	cancel context.CancelFunc
	err    error // returned from HandleEvent when set
	accept []error
}

func (h *recHandler) HandleEvent(ctx context.Context, ev ci.Event) error {
	h.mu.Lock()
	h.events = append(h.events, ev)
	h.mu.Unlock()
	if h.err != nil {
		return h.err
	}
	if len(ev.Available) > 0 {
		refs := make([]string, 0, len(ev.Available))
		for _, o := range ev.Available {
			refs = append(refs, o.Ref)
		}
		err := h.pool.Accept(ctx, refs)
		badRef := h.pool.Accept(ctx, []string{"not-a-number"})
		h.mu.Lock()
		h.accept = append(h.accept, err, badRef)
		h.mu.Unlock()
	}
	if h.stop != nil && h.stop(ev) {
		h.cancel()
	}
	return nil
}

func TestRunDeliversEvents(t *testing.T) {
	f := newFakeGitHub(t)
	f.do(func() { f.sessionStats = scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2} })
	base := map[string]any{"jobId": "j1", "jobDisplayName": "build", "ownerName": "bigbadbyte", "repositoryName": "lib-devops",
		"workflowRunId": 555, "eventName": "push", "runnerRequestId": 42}
	with := func(kind string, extra map[string]any) map[string]any {
		m := map[string]any{"messageType": kind}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	msgs := []string{
		queueMessage(t, 1, 3, with("JobAvailable", nil)),
		queueMessage(t, 2, 3, with("JobStarted", map[string]any{"runnerName": "r1"})),
		queueMessage(t, 3, 0, with("JobCompleted", map[string]any{"runnerName": "r1", "result": "Failed"})),
	}
	f.do(func() { f.messages = msgs })
	p := openPool(t, f, f.spec())
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	h := &recHandler{pool: p, cancel: cancel, stop: func(ev ci.Event) bool { return len(ev.Completed) > 0 }}

	err := p.Run(ctx, h)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v, want context.Canceled", err)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.events) != 4 {
		t.Fatalf("events %d: %+v", len(h.events), h.events)
	}
	if h.events[0].Demand != 2 || len(h.events[0].Available) != 0 {
		t.Fatalf("initial event %+v", h.events[0])
	}
	av := h.events[1]
	if av.Demand != 3 || len(av.Available) != 1 || av.Available[0].Ref != "42" || av.Available[0].Job.RunID != "555" || av.Available[0].Job.Event != "push" {
		t.Fatalf("available event %+v", av)
	}
	if st := h.events[2]; len(st.Started) != 1 || st.Started[0].Runner != "r1" || st.Started[0].Job.ID != "j1" {
		t.Fatalf("started event %+v", st)
	}
	if c := h.events[3]; c.Demand != 0 || len(c.Completed) != 1 || c.Completed[0].Result != "failed" {
		t.Fatalf("completed event %+v", c)
	}
	if len(h.accept) != 2 || h.accept[0] != nil || h.accept[1] == nil || !strings.Contains(h.accept[1].Error(), `bad job ref "not-a-number"`) {
		t.Fatalf("accept results %v", h.accept)
	}
	var acquired [][]int64
	var open int
	f.do(func() { acquired, open = f.acquired, f.sessions })
	if len(acquired) != 1 || !slices.Equal(acquired[0], []int64{42}) {
		t.Fatalf("acquired %v", acquired)
	}
	for _, id := range []string{"1", "2", "3"} {
		if f.count("DELETE /queue/"+id) != 1 {
			t.Fatalf("message %s not acked: %v", id, f.reqs())
		}
	}
	// Session closed, pool state updated.
	if open != 0 || f.count("DELETE "+setsPath+"/101/sessions/") != 1 {
		t.Fatalf("session not closed: open=%d %v", open, f.reqs())
	}
	if p.session != nil {
		t.Fatal("session must be cleared after Run")
	}
	if info := p.Info(); info.ID != "101" || !slices.Equal(info.Labels, []string{"self-hosted", "bbb-ci"}) {
		t.Fatalf("info %+v", info)
	}
}

func TestRunHandlerError(t *testing.T) {
	f := newFakeGitHub(t)
	p := openPool(t, f, f.spec())
	boom := errors.New("boom")
	err := p.Run(context.Background(), &recHandler{err: boom})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if f.openSessions() != 0 {
		t.Fatal("session not closed after handler error")
	}
}

func TestRunErrors(t *testing.T) {
	t.Run("ensure", func(t *testing.T) {
		f := newFakeGitHub(t)
		f.do(func() { f.fail["GET "+setsPath] = 500 })
		p := openPool(t, f, f.spec())
		if err := p.Run(context.Background(), &recHandler{}); err == nil || !strings.Contains(err.Error(), "get scale set") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("session", func(t *testing.T) {
		f := newFakeGitHub(t)
		f.addSet("bbb", 1, []string{"self-hosted", "bbb-ci"}, nil)
		f.do(func() { f.fail["POST "+setsPath+"/101/sessions"] = 500 })
		p := openPool(t, f, f.spec())
		if err := p.Run(context.Background(), &recHandler{}); err == nil || !strings.Contains(err.Error(), "open message session") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("listener config", func(t *testing.T) {
		f := newFakeGitHub(t)
		f.addSet("bbb", 1, []string{"self-hosted", "bbb-ci"}, nil)
		spec := f.spec()
		spec.MaxRunners = -1
		p := openPool(t, f, spec)
		if err := p.Run(context.Background(), &recHandler{}); err == nil || !strings.Contains(err.Error(), "maxRunners") {
			t.Fatalf("err = %v", err)
		}
		if f.openSessions() != 0 {
			t.Fatal("session not closed")
		}
	})
}

func TestToEventEdgeCases(t *testing.T) {
	ev := ToEvent(&scaleset.RunnerScaleSetMessage{})
	if ev.Demand != -1 || ev.Available != nil || ev.Started != nil || ev.Completed != nil {
		t.Fatalf("empty message: %+v", ev)
	}
	ev = ToEvent(&scaleset.RunnerScaleSetMessage{JobAvailableMessages: []*scaleset.JobAvailable{
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 1, WorkflowRunID: 0}},
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 2, WorkflowRunID: -5}},
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 3, WorkflowRunID: 9}},
	}})
	if len(ev.Available) != 3 || ev.Available[0].Job.RunID != "" || ev.Available[1].Job.RunID != "" || ev.Available[2].Job.RunID != "9" {
		t.Fatalf("run ids: %+v", ev.Available)
	}
}

func TestLabelHelpers(t *testing.T) {
	if n := labelNames(nil); n == nil || len(n) != 0 {
		t.Fatalf("labelNames(nil) = %#v", n)
	}
	l := func(ns ...string) []scaleset.Label {
		out := []scaleset.Label{}
		for _, n := range ns {
			out = append(out, scaleset.Label{Name: n})
		}
		return out
	}
	cases := []struct {
		a, b []scaleset.Label
		want bool
	}{
		{l(), l(), true},
		{l("a", "B"), l("b", "A"), true},
		{l("a"), l("a", "b"), false},
		{l("a", "a"), l("a", "b"), false},
		{l("a", "c"), l("a", "b"), false},
	}
	for _, c := range cases {
		if got := sameLabels(c.a, c.b); got != c.want {
			t.Errorf("sameLabels(%v,%v) = %v", labelNames(c.a), labelNames(c.b), got)
		}
	}
	if m := MissingLabels(nil, nil); m != nil {
		t.Fatalf("MissingLabels(nil,nil) = %v", m)
	}
}

func TestSysInfo(t *testing.T) {
	si := sysInfo("1.2.3", 9)
	want := scaleset.SystemInfo{System: "runbox", Subsystem: "docker-sysbox", Version: "1.2.3", CommitSHA: "NA", ScaleSetID: 9}
	if si != want {
		t.Fatalf("sysInfo = %+v", si)
	}
}
