package regcache

import (
	"fmt"
	"os"
	"regexp"
	"sync/atomic"
	"testing"
	"time"
)

// putImage stores a manifest referencing the given layers under repo.
func putImage(t *testing.T, s *Store, repo string, layers ...string) string {
	t.Helper()
	ls := ""
	for i, l := range layers {
		if i > 0 {
			ls += ","
		}
		ls += fmt.Sprintf(`{"digest":"%s"}`, l)
	}
	man := []byte(fmt.Sprintf(`{"schemaVersion":2,"repo":%q,"layers":[%s]}`, repo, ls))
	dg := digestOf(man)
	if err := s.PutManifest(dg, "application/vnd.oci.image.manifest.v1+json", repo, man, nil); err != nil {
		t.Fatal(err)
	}
	return dg
}

func rules(def time.Duration, list ...Rule) *Rules {
	for i := range list {
		list[i].Name = RuleName(i, list[i].Match.String())
	}
	return &Rules{Default: Settings{Rule: DefaultRule, MaxAge: def, Cache: true}, List: list}
}

func TestRuleTTLEvictsWholeImageFromDisk(t *testing.T) {
	s, clk := storeWithClock(t)
	prL := putBlob(t, s, "ghcr.io/o/app-pr-1", 100, 1)
	pr := putImage(t, s, "ghcr.io/o/app-pr-1", prL)
	relL := putBlob(t, s, "ghcr.io/o/app", 100, 2)
	rel := putImage(t, s, "ghcr.io/o/app", relL)
	p := Policy{Strategy: EvictLRU, Rules: rules(30*24*time.Hour,
		Rule{Match: regexp.MustCompile(`^ghcr\.io/o/.+-pr-`), MaxAge: 24 * time.Hour})}
	_ = p.Validate()
	clk.Add(25 * time.Hour)
	res := NewEvictor(s, p, clk.Now).Sweep()
	if has(s, pr) || has(s, prL) {
		t.Fatal("PR image past its 1d TTL must be gone, manifest AND layer, in one sweep")
	}
	if !has(s, rel) || !has(s, relL) {
		t.Fatal("release image (30d default) must stay")
	}
	if res.Images != 1 || res.ByReason[ReasonTTL] == 0 {
		t.Fatalf("result: %+v", res)
	}
	for _, d := range []string{pr, prL} {
		if _, err := osStat(s.path(d == pr, d)); err == nil {
			t.Fatal("file still on disk: " + d[:19])
		}
	}
}

func TestTTLCountsFromLastUse(t *testing.T) {
	s, clk := storeWithClock(t)
	l := putBlob(t, s, "docker.io/x/y", 100, 1)
	m := putImage(t, s, "docker.io/x/y", l)
	p := Policy{Strategy: EvictTTL, MaxAge: 48 * time.Hour}
	_ = p.Validate()
	e := NewEvictor(s, p, clk.Now)
	for i := 0; i < 5; i++ { // used every day for 5 days: never expires
		clk.Add(24 * time.Hour)
		_, _, _ = s.Manifest(m, "docker.io/x/y")
		e.Sweep()
	}
	if !has(s, m) || !has(s, l) {
		t.Fatal("image in daily use expired (TTL must count from last use, not store time)")
	}
	clk.Add(49 * time.Hour)
	e.Sweep()
	if has(s, m) || has(s, l) {
		t.Fatal("unused for 49h with a 48h TTL: must be gone")
	}
}

func TestPinSurvivesSizePressureAndTTL(t *testing.T) {
	s, clk := storeWithClock(t)
	pl := putBlob(t, s, "docker.io/library/postgres", 400, 1)
	pin := putImage(t, s, "docker.io/library/postgres", pl)
	clk.Add(time.Minute)
	ol := putBlob(t, s, "docker.io/other/x", 400, 2)
	other := putImage(t, s, "docker.io/other/x", ol)
	p := Policy{Limit: 1000, HighWater: 50, LowWater: 10, Strategy: EvictOldest, MaxAge: time.Hour,
		Rules: rules(time.Hour, Rule{Match: regexp.MustCompile(`^docker\.io/library/postgres$`), Pin: true})}
	_ = p.Validate()
	clk.Add(1000 * time.Hour) // way past every TTL, and above high water
	NewEvictor(s, p, clk.Now).Sweep()
	if !has(s, pin) || !has(s, pl) {
		t.Fatal("pinned image evicted")
	}
	if has(s, other) || has(s, ol) {
		t.Fatal("unpinned image should be gone")
	}
	byRule, pinned := NewEvictor(s, p, clk.Now).Usage()
	if pinned < 400 || byRule[RuleName(0, `^docker\.io/library/postgres$`)] < 400 {
		t.Fatalf("usage: %v pinned=%d", byRule, pinned)
	}
}

func TestSharedLayerKeptWhileAnotherImageNeedsIt(t *testing.T) {
	s, clk := storeWithClock(t)
	base := putBlob(t, s, "ghcr.io/o/a-pr-1", 200, 1)
	_ = putBlob(t, s, "ghcr.io/o/b", 0, 0)
	pr := putImage(t, s, "ghcr.io/o/a-pr-1", base)
	keep := putImage(t, s, "ghcr.io/o/b", base) // same base layer
	p := Policy{Strategy: EvictLRU, Rules: rules(30*24*time.Hour,
		Rule{Match: regexp.MustCompile(`-pr-`), MaxAge: time.Hour})}
	_ = p.Validate()
	clk.Add(2 * time.Hour)
	_, _, _ = s.Manifest(keep, "ghcr.io/o/b")
	NewEvictor(s, p, clk.Now).Sweep()
	if has(s, pr) {
		t.Fatal("expired PR manifest must go")
	}
	if !has(s, base) || !has(s, keep) {
		t.Fatal("layer still needed by another cached image was removed")
	}
}

func TestExcludeIsPin(t *testing.T) {
	s, clk := storeWithClock(t)
	l := putBlob(t, s, "docker.io/library/alpine", 100, 1)
	m := putImage(t, s, "docker.io/library/alpine", l)
	p := Policy{Strategy: EvictTTL, MaxAge: time.Hour, Exclude: []*regexp.Regexp{regexp.MustCompile(`^docker\.io/library/alpine$`)}}
	_ = p.Validate()
	clk.Add(1000 * time.Hour)
	NewEvictor(s, p, clk.Now).Sweep()
	if !has(s, m) || !has(s, l) {
		t.Fatal("eviction.exclude must protect like pin")
	}
}

// Ownership and last use survive a restart: rules still match old objects
// and TTLs don't restart from file mtimes.
func TestMetaSurvivesRestart(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)}
	dir := t.TempDir()
	s, _ := OpenStore(dir, clk.Now)
	l := putBlob(t, s, "ghcr.io/o/app-pr-9", 100, 1)
	m := putImage(t, s, "ghcr.io/o/app-pr-9", l)
	clk.Add(10 * time.Hour)
	_, _, _ = s.Manifest(m, "ghcr.io/o/app-pr-9")
	if err := s.SaveMeta(true); err != nil {
		t.Fatal(err)
	}
	s2, err := OpenStore(dir, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	var repos []string
	var last time.Time
	for _, c := range s2.Snapshot() {
		if c.Digest == m {
			repos, last = c.Repos, c.LastUsed
		}
	}
	if len(repos) != 1 || repos[0] != "ghcr.io/o/app-pr-9" || !last.Equal(clk.Now()) {
		t.Fatalf("after restart: repos=%v lastUsed=%v want %v", repos, last, clk.Now())
	}
	p := Policy{Strategy: EvictLRU, Rules: rules(30*24*time.Hour, Rule{Match: regexp.MustCompile(`-pr-`), MaxAge: 24 * time.Hour})}
	_ = p.Validate()
	clk.Add(25 * time.Hour)
	NewEvictor(s2, p, clk.Now).Sweep()
	if has(s2, m) || has(s2, l) {
		t.Fatal("rule did not apply to objects from before the restart")
	}
}

func TestOnFullCallback(t *testing.T) {
	s, clk := storeWithClock(t)
	NewEvictor(s, Policy{Limit: 100, HardCap: true}, clk.Now)
	var n atomic.Int32
	s.OnFull(func() { n.Add(1) })
	b := make([]byte, 300)
	w := s.NewBlobWriter(digestOf(b), "r/x", nil)
	_, _ = w.Write(b)
	_ = w.Commit()
	if n.Load() == 0 {
		t.Fatal("hard-cap refusal did not signal OnFull")
	}
}

func TestRulesFor(t *testing.T) {
	f := false
	r := rules(720*time.Hour,
		Rule{Match: regexp.MustCompile(`^docker\.io/library/`), Pin: true},
		Rule{Match: regexp.MustCompile(`^docker\.io/`), MaxAge: 7 * 24 * time.Hour, StaleOnError: &f, UpstreamTimeout: 5 * time.Second},
		Rule{Match: regexp.MustCompile(`^quay\.io/huge$`), NoCache: true})
	r.Default.StaleOnError, r.Default.StaleMaxAge, r.Default.UpstreamTimeout = true, 168*time.Hour, 30*time.Second
	if s := r.For("docker.io/library/busybox"); !s.Pin || !s.StaleOnError || s.Rule != `0:^docker\.io/library/` {
		t.Fatalf("pin rule: %+v", s)
	}
	if s := r.For("docker.io/x/y"); s.MaxAge != 168*time.Hour || s.StaleOnError || s.UpstreamTimeout != 5*time.Second || s.StaleMaxAge != 168*time.Hour {
		t.Fatalf("ttl rule: %+v", s)
	}
	if s := r.For("quay.io/huge"); s.Cache {
		t.Fatal("cache: false not applied")
	}
	if s := r.For("ghcr.io/a/b"); s.Rule != DefaultRule || s.MaxAge != 720*time.Hour || s.UpstreamTimeout != 30*time.Second {
		t.Fatalf("default: %+v", s)
	}
}

func osStat(p string) (any, error) { return os.Stat(p) }

// exclude and rules together: exclude still pins, rules apply to the rest.
func TestExcludeWithRules(t *testing.T) {
	s, clk := storeWithClock(t)
	al := putBlob(t, s, "docker.io/library/alpine", 100, 1)
	am := putImage(t, s, "docker.io/library/alpine", al)
	xl := putBlob(t, s, "docker.io/x/y", 100, 2)
	xm := putImage(t, s, "docker.io/x/y", xl)
	p := Policy{Strategy: EvictLRU, MaxAge: 720 * time.Hour,
		Exclude: []*regexp.Regexp{regexp.MustCompile(`^docker\.io/library/alpine$`)},
		Rules:   rules(720*time.Hour, Rule{Match: regexp.MustCompile(`^docker\.io/`), MaxAge: time.Hour})}
	_ = p.Validate()
	clk.Add(2 * time.Hour)
	NewEvictor(s, p, clk.Now).Sweep()
	if !has(s, am) || !has(s, al) {
		t.Fatal("excluded image evicted by a broader rule (exclude must come first)")
	}
	if has(s, xm) || has(s, xl) {
		t.Fatal("1h rule not applied")
	}
}
