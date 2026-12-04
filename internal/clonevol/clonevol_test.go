package clonevol

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bigbadbyte/runbox/internal/testutil"
)

type clock struct{ t time.Time }

func (c *clock) Now() time.Time      { return c.t }
func (c *clock) Add(d time.Duration) { c.t = c.t.Add(d) }
func put(t *testing.T, p, s string) {
	mustDo(t, os.MkdirAll(filepath.Dir(p), 0o755))
	mustDo(t, os.WriteFile(p, []byte(s), 0o644))
}
func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func read(p string) string { b, _ := os.ReadFile(p); return string(b) }

type rule struct{ repo string }

func (r rule) Matches(repo, _, _, _ string) bool { return repo == r.repo }
func (rule) NeedsRef() bool                      { return false }
func (rule) MatchesRef(string, bool, bool) bool  { return true }

type events struct {
	promo []string
	setup int
}

func newPool(t *testing.T, mut func(*Options)) (*Pool, *testutil.FakeClone, *clock, *events) {
	t.Helper()
	be := testutil.NewFakeClone()
	c := &clock{t: time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)}
	ev := &events{}
	o := Options{Dir: t.TempDir(), Interval: 10 * time.Minute, Now: c.Now, Rules: []Rule{rule{"org/app"}},
		OnPromotion:  func(r, why string) { ev.promo = append(ev.promo, r+":"+why) },
		OnCloneSetup: func(float64) { ev.setup++ }}
	if mut != nil {
		mut(&o)
	}
	p, err := Open(be, o)
	mustDo(t, err)
	return p, be, c, ev
}

// The whole cycle: empty first clone, promotion stages latest, swap after
// the interval, new runners see the base, running ones keep their clone.
func TestCloneRefreshCycle(t *testing.T) {
	p, _, clk, ev := newPool(t, nil)
	ctx := context.Background()
	c1, err := p.Clone(ctx, "r1")
	mustDo(t, err)
	if es, _ := os.ReadDir(c1); len(es) != 0 {
		t.Fatal("no base yet: the first clone is empty")
	}
	put(t, filepath.Join(c1, "image", "layer"), "warm")
	if ok, why := p.Eligible(context.Background(), Facts{Repo: "org/app"}); !ok {
		t.Fatalf("eligible: %s", why)
	}
	if r, err := p.Promote(ctx, "r1"); err != nil || r != "promoted" {
		t.Fatalf("promote: %s %v", r, err)
	}
	mustDo(t, p.Release("r1"))
	if c, _ := p.Clone(ctx, "r2"); read(filepath.Join(c, "image", "layer")) != "" {
		t.Fatal("latest is staged, not active: r2 still starts empty")
	}
	if ok, _ := p.Swap(); !ok {
		t.Fatal("first swap happens at once")
	}
	c3, _ := p.Clone(ctx, "r3")
	if read(filepath.Join(c3, "image", "layer")) != "warm" {
		t.Fatal("r3 clones the new active base")
	}
	if es, _ := os.ReadDir(filepath.Join(p.o.Dir, "clones", "r2")); len(es) != 0 {
		t.Fatal("r2 keeps the clone it started with")
	}
	// a second promotion inside the interval is staged but not swapped yet
	put(t, filepath.Join(c3, "image", "layer"), "warmer")
	mustDo(t, errOf(p.Promote(ctx, "r3")))
	if ok, _ := p.Swap(); ok {
		t.Fatal("swap no sooner than the interval")
	}
	clk.Add(10 * time.Minute)
	if ok, _ := p.Swap(); !ok {
		t.Fatal("swap after the interval")
	}
	c4, _ := p.Clone(ctx, "r4")
	if read(filepath.Join(c4, "image", "layer")) != "warmer" {
		t.Fatal("r4 sees the second base")
	}
	if ev.setup != 4 || strings.Join(ev.promo, ",") != "promoted:,promoted:" {
		t.Fatalf("events %+v", ev)
	}
	// rollback: previous becomes active
	mustDo(t, p.Rollback())
	c5, _ := p.Clone(ctx, "r5")
	if read(filepath.Join(c5, "image", "layer")) != "warm" {
		t.Fatal("rollback restores the previous base")
	}
	if p.Rollback() == nil {
		t.Fatal("only one rollback level")
	}
}

func errOf(_ string, err error) error { return err }

func TestEligible(t *testing.T) {
	p, _, _, _ := newPool(t, nil)
	if ok, why := p.Eligible(context.Background(), Facts{Repo: "evil/fork"}); ok || why != "rule" {
		t.Fatalf("non-matching job: %v %s", ok, why)
	}
	p2, _, _, _ := newPool(t, func(o *Options) { o.Rules = nil })
	if ok, _ := p2.Eligible(context.Background(), Facts{Repo: "org/app"}); ok {
		t.Fatal("no rules: never refresh")
	}
}

// prepare: files steps delete matching relative paths before staging; the
// runner's own clone is untouched.
func TestPromotePrepare(t *testing.T) {
	p, _, _, _ := newPool(t, func(o *Options) {
		st, err := NewStep(StepSpec{Type: "files", Delete: []string{`tmp/.*`, `containers`}})
		mustDo(t, err)
		o.Prepare = []Step{st}
	})
	ctx := context.Background()
	c, _ := p.Clone(ctx, "r1")
	put(t, filepath.Join(c, "image", "keep"), "k")
	put(t, filepath.Join(c, "tmp", "a", "x"), "x")
	put(t, filepath.Join(c, "containers", "id", "cfg"), "c")
	mustDo(t, errOf(p.Promote(ctx, "r1")))
	latest := filepath.Join(p.o.Dir, "latest")
	if read(filepath.Join(latest, "image", "keep")) != "k" || exists(filepath.Join(latest, "tmp", "a")) || exists(filepath.Join(latest, "containers")) {
		t.Fatal("prepare must delete tmp/* and containers, keep image")
	}
	if !exists(filepath.Join(c, "tmp", "a", "x")) {
		t.Fatal("the runner's own clone is not modified")
	}
	if es, _ := os.ReadDir(filepath.Join(p.o.Dir, "stage")); len(es) != 0 {
		t.Fatal("the stage working copy is removed")
	}
}

// prepare: owner gives every path of the stage copy one owner (lchown, so a
// symlink is changed, never its target); paths limits it; the runner's own
// clone keeps the job's owners.
func TestPromotePrepareOwner(t *testing.T) {
	var got = map[string][2]int{}
	lchown = func(path string, uid, gid int) error { got[path] = [2]int{uid, gid}; return nil }
	t.Cleanup(func() { lchown = os.Lchown })
	all, err := NewStep(StepSpec{Type: "owner", UID: 1001, GID: 1002})
	mustDo(t, err)
	p, _, _, _ := newPool(t, func(o *Options) { o.Prepare = []Step{all} })
	ctx := context.Background()
	c, _ := p.Clone(ctx, "r1")
	put(t, filepath.Join(c, "repo", ".git", "HEAD"), "ref")
	put(t, filepath.Join(c, "repo", "a.txt"), "a")
	mustDo(t, os.Symlink("/etc/passwd", filepath.Join(c, "repo", "link")))
	mustDo(t, errOf(p.Promote(ctx, "r1")))
	stage := filepath.Join(p.o.Dir, "stage", "r1")
	for _, rel := range []string{"", "repo", "repo/.git", "repo/.git/HEAD", "repo/a.txt", "repo/link"} {
		if got[filepath.Join(stage, rel)] != [2]int{1001, 1002} {
			t.Errorf("%q: owner %v, want 1001:1002", rel, got[filepath.Join(stage, rel)])
		}
	}
	for path := range got {
		if !strings.HasPrefix(path, stage) {
			t.Fatalf("only the stage copy is changed, not %s", path)
		}
	}

	got = map[string][2]int{}
	some, err := NewStep(StepSpec{Type: "owner", UID: 1, GID: 1, Paths: []string{`repo/\.git(/.*)?`}})
	mustDo(t, err)
	p2, _, _, _ := newPool(t, func(o *Options) { o.Prepare = []Step{some} })
	c2, _ := p2.Clone(ctx, "r2")
	put(t, filepath.Join(c2, "repo", ".git", "HEAD"), "ref")
	put(t, filepath.Join(c2, "repo", "a.txt"), "a")
	mustDo(t, errOf(p2.Promote(ctx, "r2")))
	st2 := filepath.Join(p2.o.Dir, "stage", "r2")
	if _, ok := got[filepath.Join(st2, "repo", ".git", "HEAD")]; !ok || len(got) != 3 { // root, .git, HEAD
		t.Fatalf("paths: only the root and repo/.git/**: %v", got)
	}
}

// A failing step fails the promotion (latest unchanged, counted as failed).
func TestPromotePrepareError(t *testing.T) {
	lchown = func(string, int, int) error { return os.ErrPermission }
	t.Cleanup(func() { lchown = os.Lchown })
	st, _ := NewStep(StepSpec{Type: "owner", UID: 0, GID: 0})
	p, _, _, ev := newPool(t, func(o *Options) { o.Prepare = []Step{st} })
	ctx := context.Background()
	c, _ := p.Clone(ctx, "r1")
	put(t, filepath.Join(c, "x"), "x")
	if r, err := p.Promote(ctx, "r1"); r != "failed" || err == nil || !strings.Contains(err.Error(), "prepare") {
		t.Fatalf("got %s %v", r, err)
	}
	if exists(filepath.Join(p.o.Dir, "latest")) || len(ev.promo) != 1 || ev.promo[0] != "failed:" {
		t.Fatalf("latest untouched, one failed event: %v", ev.promo)
	}
}

// The step registry: both built-in types, a clear error for an unknown one,
// validation per type.
func TestStepRegistry(t *testing.T) {
	if n := StepNames(); len(n) != 2 || n[0] != "files" || n[1] != "owner" {
		t.Fatalf("names: %v", n)
	}
	if _, err := NewStep(StepSpec{Type: "docker"}); err == nil || !strings.Contains(err.Error(), "have: files, owner") {
		t.Fatalf("unknown type: %v", err)
	}
	o, _ := LookupStep("owner")
	if e := o.Validate(StepSpec{UID: -1, GID: 0}); len(e) != 1 {
		t.Fatalf("negative id: %v", e)
	}
	if e := o.Validate(StepSpec{UID: 0, GID: 0, Paths: []string{"("}}); len(e) != 1 {
		t.Fatalf("bad paths pattern: %v", e)
	}
	f, _ := LookupStep("files")
	if e := f.Validate(StepSpec{}); len(e) != 1 || !strings.Contains(e[0].Error(), "at least one") {
		t.Fatalf("files without delete: %v", e)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("a duplicate registration panics")
		}
	}()
	RegisterStep(StepInfo{Name: "files"}, nil)
}

// Size gates: a too-large base is skipped (latest unchanged); the runner
// limit is maxSize minus the base; low space refuses clones and promotions.
func TestSizeGates(t *testing.T) {
	p, be, _, ev := newPool(t, func(o *Options) { o.MaxBase = 10; o.MaxRunner = 100 << 20 })
	ctx := context.Background()
	c, _ := p.Clone(ctx, "r1")
	if be.Limits[c] != 100<<20 {
		t.Fatalf("no base: limit = maxSize, got %d", be.Limits[c])
	}
	put(t, filepath.Join(c, "big"), strings.Repeat("x", 11))
	if r, err := p.Promote(ctx, "r1"); r != "skipped" || err == nil || !strings.Contains(err.Error(), "above the base limit") {
		t.Fatalf("too large: %s %v", r, err)
	}
	if exists(filepath.Join(p.o.Dir, "latest")) {
		t.Fatal("a skipped promotion leaves latest as it was")
	}
	put(t, filepath.Join(c, "big"), "12345")
	mustDo(t, errOf(p.Promote(ctx, "r1")))
	_, _ = p.Swap()
	c2, _ := p.Clone(ctx, "r2")
	if be.Limits[c2] != 100<<20-5 {
		t.Fatalf("limit = maxSize - base: got %d", be.Limits[c2])
	}
	be.SetFree(1 << 20)
	if _, err := p.Clone(ctx, "r3"); !errors.Is(err, ErrLowSpace) {
		t.Fatalf("low space: %v", err)
	}
	if r, _ := p.Promote(ctx, "r2"); r != "skipped" {
		t.Fatalf("low space promotion: %s", r)
	}
	if got := strings.Join(ev.promo, ","); got != "skipped:too_large,promoted:,skipped:low_space" {
		t.Fatalf("events %s", got)
	}
}

// Clone is idempotent (adoption, retried start); failures leave nothing.
func TestCloneEdges(t *testing.T) {
	p, be, _, _ := newPool(t, func(o *Options) { o.MaxRunner = 1 << 30 })
	ctx := context.Background()
	a, _ := p.Clone(ctx, "r1")
	put(t, filepath.Join(a, "f"), "data")
	b, err := p.Clone(ctx, "r1")
	if err != nil || b != a || read(filepath.Join(b, "f")) != "data" {
		t.Fatal("a second Clone for the same runner returns the existing clone")
	}
	be.Fail["Limit"] = errors.New("quota off")
	if _, err := p.Clone(ctx, "r2"); err == nil || exists(filepath.Join(p.o.Dir, "clones", "r2")) {
		t.Fatalf("a failed limit removes the clone: %v", err)
	}
	be.Fail["Limit"] = nil
	be.Fail["Snapshot"] = errors.New("no space")
	if _, err := p.Clone(ctx, "r3"); err == nil {
		t.Fatal("snapshot failure surfaces")
	}
	if r, err := p.Promote(ctx, "r1"); r != "failed" || err == nil {
		t.Fatalf("promotion snapshot failure: %s %v", r, err)
	}
	if _, err := p.Promote(ctx, "nope"); err == nil {
		t.Fatal("no clone, no promotion")
	}
	mustDo(t, p.Release("gone")) // releasing an absent clone is fine
}

func TestStats(t *testing.T) {
	p, _, clk, _ := newPool(t, nil)
	ctx := context.Background()
	if s := p.Stats(); s.ActiveBytes != -1 || s.ActiveAge != 0 {
		t.Fatalf("no base: unknown, not zero: %+v", s)
	}
	c, _ := p.Clone(ctx, "r1")
	put(t, filepath.Join(c, "f"), "1234")
	mustDo(t, errOf(p.Promote(ctx, "r1")))
	if s := p.Stats(); s.LatestBytes != 4 {
		t.Fatalf("latest staged: %+v", s)
	}
	_, _ = p.Swap()
	clk.Add(time.Minute)
	c2, _ := p.Clone(ctx, "r2")
	put(t, filepath.Join(c2, "g"), "56")
	s := p.Stats()
	if s.ActiveBytes != 4 || s.ActiveAge != time.Minute || s.Clones["r2"] != [2]int64{2, 6} {
		t.Fatalf("stats %+v", s)
	}
}

func TestOpenChecksDir(t *testing.T) {
	be := testutil.NewFakeClone()
	f := filepath.Join(t.TempDir(), "file")
	put(t, f, "x")
	if _, err := Open(be, Options{Dir: filepath.Join(f, "sub")}); err == nil {
		t.Fatal("pool under a file must fail")
	}
}

// countingBackend counts Total calls (a tree walk on btrfs).
type countingBackend struct {
	*testutil.FakeClone
	totals int
}

func (c *countingBackend) Total(path string) (int64, error) {
	c.totals++
	return c.FakeClone.Total(path)
}

// Base sizes are measured once per generation, not per scrape or clone;
// a reopened pool (daemon restart) measures its existing slots once.
func TestSizesCached(t *testing.T) {
	be := &countingBackend{FakeClone: testutil.NewFakeClone()}
	dir := t.TempDir()
	p, err := Open(be, Options{Dir: dir, Interval: time.Minute, MaxRunner: 1 << 30, Rules: []Rule{rule{"org/app"}}})
	mustDo(t, err)
	ctx := context.Background()
	c, _ := p.Clone(ctx, "r1")
	put(t, filepath.Join(c, "f"), "1234")
	mustDo(t, errOf(p.Promote(ctx, "r1")))
	_, _ = p.Swap()
	before := be.totals
	for i := 0; i < 5; i++ {
		_ = p.Stats()
		_, _ = p.Clone(ctx, fmt.Sprintf("x%d", i))
	}
	if be.totals != before {
		t.Fatalf("Stats/Clone walked the tree %d times", be.totals-before)
	}
	if be.Limits[filepath.Join(dir, "clones", "x0")] != 1<<30-4 {
		t.Fatalf("limit from the cached base size: %d", be.Limits[filepath.Join(dir, "clones", "x0")])
	}
	p2, err := Open(be, Options{Dir: dir, Interval: time.Minute})
	mustDo(t, err)
	if s := p2.Stats(); s.ActiveBytes != 4 {
		t.Fatalf("reopened pool knows its base: %+v", s)
	}
}

// refRule needs the run's ref: main only.
type refRule struct{}

func (refRule) Matches(repo, _, _, _ string) bool { return repo == "org/app" }
func (refRule) NeedsRef() bool                    { return true }
func (refRule) MatchesRef(ref string, prot, fork bool) bool {
	return !fork && ref == "refs/heads/main" && prot
}

// The ref lookup runs only when a ref rule is a candidate; unknown facts
// (lookup error, no lookup) never promote.
func TestEligibleRefs(t *testing.T) {
	p, _, _, _ := newPool(t, func(o *Options) { o.Rules = []Rule{refRule{}} })
	ctx := context.Background()
	calls := 0
	look := func(ref string, prot, fork bool, err error) func(context.Context) (string, bool, bool, error) {
		return func(context.Context) (string, bool, bool, error) { calls++; return ref, prot, fork, err }
	}
	if ok, _ := p.Eligible(ctx, Facts{Repo: "other/x", RefLookup: look("refs/heads/main", true, false, nil)}); ok || calls != 0 {
		t.Fatal("no candidate rule: no lookup")
	}
	if ok, why := p.Eligible(ctx, Facts{Repo: "org/app", RefLookup: look("refs/heads/main", true, false, nil)}); !ok || why != "" {
		t.Fatalf("protected main: %s", why)
	}
	if ok, why := p.Eligible(ctx, Facts{Repo: "org/app", RefLookup: look("refs/heads/main", true, true, nil)}); ok || why != "rule" {
		t.Fatalf("fork: %v %s", ok, why)
	}
	if ok, why := p.Eligible(ctx, Facts{Repo: "org/app", RefLookup: look("", false, false, errors.New("403"))}); ok || why != "ref_lookup" {
		t.Fatalf("lookup error: %v %s", ok, why)
	}
	if ok, why := p.Eligible(ctx, Facts{Repo: "org/app"}); ok || why != "ref_lookup" {
		t.Fatalf("no lookup available: %v %s", ok, why)
	}
	// a plain rule that matches wins without any lookup
	p2, _, _, _ := newPool(t, func(o *Options) { o.Rules = []Rule{refRule{}, rule{"org/app"}} })
	calls = 0
	if ok, _ := p2.Eligible(ctx, Facts{Repo: "org/app", RefLookup: look("x", false, false, nil)}); !ok || calls != 0 {
		t.Fatalf("plain rule: ok=%v calls=%d", ok, calls)
	}
}

// A copying backend (zfs Freezer) skips a promotion whose copy would go
// below the reserve, even when the pool is not short yet.
func TestPromoteCopyNeedsRoom(t *testing.T) {
	be := &freezingFake{FakeClone: testutil.NewFakeClone()}
	ev := &events{}
	p, err := Open(be, Options{Dir: t.TempDir(), Interval: time.Minute, Rules: []Rule{rule{"org/app"}},
		OnPromotion: func(r, why string) { ev.promo = append(ev.promo, r+":"+why) }})
	mustDo(t, err)
	ctx := context.Background()
	c, _ := p.Clone(ctx, "r1")
	put(t, filepath.Join(c, "data"), strings.Repeat("x", 4096))
	be.SetFree(6<<30 + 1024) // above the 6 GiB reserve (5 + 1 slack), but not by the base's size
	p.o.Space.Check()
	if r, err := p.Promote(ctx, "r1"); r != "skipped" || err == nil || !strings.Contains(err.Error(), "free-space reserve") {
		t.Fatalf("copy room: %s %v", r, err)
	}
	be.SetFree(1 << 40)
	p.o.Space.Check()
	if r, err := p.Promote(ctx, "r1"); r != "promoted" || err != nil {
		t.Fatalf("room again: %s %v", r, err)
	}
	if got := strings.Join(ev.promo, ","); got != "skipped:low_space,promoted:" {
		t.Fatalf("events %s", got)
	}
}

// freezingFake: the fake as a copying backend (Freeze = read-only snapshot).
type freezingFake struct{ *testutil.FakeClone }

func (f *freezingFake) Freeze(src, dst string) error { return f.Snapshot(src, dst, true) }

func TestPoolRunners(t *testing.T) {
	p, _, _, _ := newPool(t, nil)
	ctx := context.Background()
	_, _ = p.Clone(ctx, "r1")
	_, _ = p.Clone(ctx, "r2")
	got, err := p.Runners()
	if err != nil || strings.Join(got, ",") != "r1,r2" {
		t.Fatalf("%v %v", got, err)
	}
}
