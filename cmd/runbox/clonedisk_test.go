package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bigbadbyte/runbox/internal/ci"
	"github.com/bigbadbyte/runbox/internal/clonevol"
	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/metrics"
	"github.com/bigbadbyte/runbox/internal/privdrop"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/scaler"
	"github.com/bigbadbyte/runbox/internal/testutil"
)

// cloneVolume: a cloned volume at mountPath (any path: nothing special
// about /var/lib/docker).
func cloneVolume(uri string) config.Volume { return cloneVolumeAt(uri, "/var/lib/docker") }

func cloneVolumeAt(uri, mount string) config.Volume {
	return config.Volume{MountPath: mount, Mode: "rwx", MaxSize: "1GiB", Source: config.VolumeSource{Clone: &config.CloneSource{
		Backend: "fake", URI: uri, MaxSize: "100MiB", Refresh: config.RefreshPolicy{Interval: config.Duration{Duration: time.Minute},
			When:    []config.RefreshRule{{Repo: "org/app", Events: []string{"push"}, Result: "success"}},
			Prepare: []config.PrepareStep{{Type: "files", Delete: []string{"tmp/.*"}}}}}}}
}

// fakeClones routes cloneBackendOf to be for the test.
func fakeClones(t *testing.T, be clonevol.Backend) {
	prev := cloneBackendOf
	cloneBackendOf = func(string) (clonevol.Backend, error) { return be, nil }
	t.Cleanup(func() { cloneBackendOf = prev })
}

// newCloneVol: a cloneVol on a fresh pool (no daemon).
func newCloneVol(t *testing.T, be clonevol.Backend, x config.Volume, got *[]string) *cloneVol {
	t.Helper()
	sp, err := spaceOf(be, x.Source.Clone)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := openPool(be, x, sp, func(r, why string) {
		if got != nil {
			*got = append(*got, r+":"+why)
		}
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cp := &clonePool{pool: pool, space: sp, uri: x.Source.Clone.URI, log: discard(), alarm: &spaceAlarm{log: discard()}}
	mo, _ := x.Mount(true)
	return &cloneVol{clonePool: cp, name: "dockerdata", mount: x.MountPath, st: &runtime.FakeStager{}, log: discard(),
		flags: runtime.Flags{ReadOnly: mo.ReadOnly, NoExec: mo.NoExec, NoSuid: mo.NoSuid, NoDev: mo.NoDev}}
}

// The daemon side: Prepare clones (staged with the volume's flags, mounted
// at its mountPath), Finished promotes only matching jobs (with the
// prepare steps applied), Release removes the clone and its staging.
func TestCloneVolFlow(t *testing.T) {
	be := testutil.NewFakeClone()
	var got []string
	cv := newCloneVol(t, be, cloneVolume(t.TempDir()), &got)
	m, err := cv.Prepare("r1")
	if err != nil || m.Target != "/var/lib/docker" || m.Source != "/stage/clone-dockerdata-r1" || m.ReadOnly {
		t.Fatalf("prepare: %+v %v", m, err)
	}
	st := cv.st.(*runtime.FakeStager)
	if f := st.Flags[m.Source]; !f.NoSuid || !f.NoDev || f.NoExec || f.ReadOnly {
		t.Fatalf("a cloned volume is nosuid,nodev by default: %+v", f)
	}
	dd := cv.pool.ClonePath("r1")
	_ = os.MkdirAll(filepath.Join(dd, "image"), 0o755)
	_ = os.WriteFile(filepath.Join(dd, "image", "l"), []byte("x"), 0o644)
	_ = os.MkdirAll(filepath.Join(dd, "tmp"), 0o755)
	_ = os.WriteFile(filepath.Join(dd, "tmp", "junk"), []byte("j"), 0o644)
	ctx := context.Background()
	cv.Finished(ctx, "r1", scaler.JobInfo{Repo: "fork/app", Event: "push", Result: "succeeded"})
	cv.Finished(ctx, "r1", scaler.JobInfo{Repo: "org/app", Event: "pull_request", Result: "succeeded"})
	if len(got) != 0 {
		t.Fatalf("non-matching jobs must not reach promotion: %v", got)
	}
	cv.Finished(ctx, "r1", scaler.JobInfo{Repo: "org/app", Event: "push", Result: "succeeded"}) // rule says success
	if strings.Join(got, ",") != "promoted:" {
		t.Fatalf("promotion (result alias): %v", got)
	}
	if ok, err := cv.pool.Swap(); !ok || err != nil {
		t.Fatalf("swap: %v %v", ok, err)
	}
	_, _ = cv.Prepare("r2")
	d2 := cv.pool.ClonePath("r2")
	if _, err := os.Stat(filepath.Join(d2, "image", "l")); err != nil {
		t.Fatal("r2 clones the promoted base")
	}
	if _, err := os.Stat(filepath.Join(d2, "tmp", "junk")); err == nil {
		t.Fatal("prepare steps removed tmp/ before promotion")
	}
	if err := cv.Release("r1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dd); err == nil || strings.Join(st.Unstaged, ",") != "clone-dockerdata-r1" {
		t.Fatalf("release removes the clone and its staging: %v", st.Unstaged)
	}
}

// Flags: a loosening flag (unsafe) drops nosuid; without restricting
// flags the clone is mounted directly; mode without w = read-only.
func TestCloneVolFlags(t *testing.T) {
	be := testutil.NewFakeClone()
	x := cloneVolume(t.TempDir())
	x.Flags, x.Unsafe = []string{"suid", "dev"}, true
	cv := newCloneVol(t, be, x, nil)
	m, err := cv.Prepare("r1")
	if err != nil || m.Source != cv.pool.ClonePath("r1") {
		t.Fatalf("no restricting flags: the clone is bound directly: %+v %v", m, err)
	}
	ro := cloneVolumeAt(t.TempDir(), "/opt/cache")
	ro.Mode = "rx"
	cr := newCloneVol(t, be, ro, nil)
	if m, _ := cr.Prepare("r1"); !m.ReadOnly || m.Target != "/opt/cache" {
		t.Fatalf("read-only clone anywhere: %+v", m)
	}
}

// Low space: no clone is made; the gate closes so the profile's jobs
// wait (no empty fallback directory); it opens again above the resume
// level (slack 1 + 1.5 x 5 GiB = 8.5 GiB).
func TestCloneVolLowSpaceGate(t *testing.T) {
	be := testutil.NewFakeClone()
	cv := newCloneVol(t, be, cloneVolume(t.TempDir()), nil)
	if ok, _ := cv.Open(); !ok {
		t.Fatal("plenty of space")
	}
	be.SetFree(1 << 30)
	cv.checkSpace()
	if ok, reason := cv.Open(); ok || reason != "space" {
		t.Fatalf("below the reserve: %v %s", ok, reason)
	}
	if _, err := cv.Prepare("r1"); !errors.Is(err, clonevol.ErrLowSpace) {
		t.Fatalf("no clone below the reserve: %v", err)
	}
	be.SetFree(7 << 30) // above the 6 GiB reserve, below 8.5 GiB resume
	cv.checkSpace()
	if ok, _ := cv.Open(); ok {
		t.Fatal("hysteresis: still closed")
	}
	be.SetFree(9 << 30)
	cv.checkSpace()
	if ok, _ := cv.Open(); !ok {
		t.Fatal("open again")
	}
}

// One pool per URI; two cloned volumes of a runner; metrics per volume.
func TestCloneVolumesOfDaemon(t *testing.T) {
	be := testutil.NewFakeClone()
	fakeClones(t, be)
	prevSt := volumeStager
	volumeStager = &runtime.FakeStager{}
	t.Cleanup(func() { volumeStager = prevSt })
	u1, u2 := t.TempDir(), t.TempDir()
	p := supProfile("a", 1)
	p.Config.Volumes = config.VolumesConfig{"dockerdata": cloneVolume(u1), "toolcache": cloneVolumeAt(u2, "/opt/hostedtoolcache")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &daemon{log: discard(), rec: metrics.New("t")}
	d.cloneCtx, d.cloneStats = ctx, metrics.NewCloneCollector()
	pm := d.rec.Profile(metrics.ProfileID{Profile: "a", ScaleSet: "a", Driver: "github"})
	vs, err := d.cloneVolumesOf(p, pm, discard(), nil)
	if err != nil || len(vs) != 2 || vs[0].Name() != "dockerdata" || vs[1].Name() != "toolcache" {
		t.Fatalf("volumes: %v %v", vs, err)
	}
	again, _ := d.cloneVolumesOf(p, pm, discard(), nil)
	if again[0].(*cloneVol).clonePool != vs[0].(*cloneVol).clonePool {
		t.Fatal("same URI, same pool")
	}
	if none, err := d.cloneVolumesOf(supProfile("plain", 1), pm, discard(), nil); len(none) != 0 || err != nil {
		t.Fatal("no cloned volume: none")
	}
	if got := clonePoolDirs(&config.Resolved{Profiles: []config.Profile{p, p}}); len(got) != 2 {
		t.Fatalf("pool dirs, each once: %v", got)
	}
	m, err := vs[1].Prepare("r1")
	if err != nil || m.Target != "/opt/hostedtoolcache" || m.Source != "/stage/clone-toolcache-r1" {
		t.Fatalf("mount %+v %v", m, err)
	}
	s := vs[1].(*cloneVol).stats("fake", 1<<30, 100<<20)
	if s.VolumeLimit != 1<<30 || s.BaseLimit != 100<<20 || len(s.Clones) != 1 || s.ActiveBytes != -1 ||
		strings.Join(s.Volumes, ",") != "toolcache" || len(s.Layers) != 1 || s.Layers[0].Layer != "pool" {
		t.Fatalf("stats %+v", s)
	}
}

// A sparse managed image adds the host layer; preallocated does not.
func TestSpaceOfLayers(t *testing.T) {
	be := testutil.NewFakeClone()
	cs := &config.CloneSource{URI: "/srv/c", Image: config.CloneImage{Size: "10GiB"}}
	sp, _ := spaceOf(be, cs)
	if n := len(sp.Check()); n != 2 {
		t.Fatalf("sparse image: pool + host, got %d", n)
	}
	cs.Image.Preallocate = true
	sp, _ = spaceOf(be, cs)
	if n := len(sp.Check()); n != 1 {
		t.Fatalf("preallocated: pool only, got %d", n)
	}
	if _, err := spaceOf(be, &config.CloneSource{Space: config.CloneSpace{Reserve: "lots"}}); err == nil {
		t.Fatal("bad level")
	}
}

func TestSpaceAlarmTransitions(t *testing.T) {
	var lines []string
	a := &spaceAlarm{log: recordLog(&lines)}
	st := func(short, warn bool, err error) []clonevol.SpaceState {
		return []clonevol.SpaceState{{Layer: "pool", Short: short, Warn: warn, Err: err}}
	}
	a.observe(st(false, false, nil)) // first ok: silent
	a.observe(st(false, true, nil))
	a.observe(st(false, true, nil)) // same: silent
	a.observe(st(true, true, nil))
	a.observe(st(true, true, errors.New("eio"))) // unknown: no transition
	a.observe(st(false, false, nil))
	got := strings.Join(lines, "|")
	for _, w := range []string{"low on free space", "below its free-space reserve", "has room again"} {
		if !strings.Contains(got, w) {
			t.Fatalf("missing %q in %s", w, got)
		}
	}
	if len(lines) != 3 {
		t.Fatalf("one line per transition: %v", lines)
	}
}

func TestCheckClonePoolAndRollback(t *testing.T) {
	be := testutil.NewFakeClone()
	fakeClones(t, be)
	uri := t.TempDir()
	p := supProfile("a", 1)
	p.Config.Volumes = config.VolumesConfig{"dockerdata": cloneVolume(uri)}
	if err := checkClonePools(p); err != nil {
		t.Fatal(err)
	}
	be.SetFree(1) // alarms, doesn't fail
	if err := checkClonePools(p); err != nil {
		t.Fatal(err)
	}
	missing := supProfile("b", 1)
	missing.Config.Volumes = config.VolumesConfig{"dockerdata": cloneVolume(filepath.Join(uri, "nope"))}
	if err := checkClonePools(missing); err == nil || !strings.Contains(err.Error(), "volumes.dockerdata.source.clone.uri") {
		t.Fatalf("missing uri: %v", err)
	}
	if checkClonePools(supProfile("plain", 1)) != nil {
		t.Fatal("no cloned volume, nothing to check")
	}
	var out strings.Builder
	res := &config.Resolved{Profiles: []config.Profile{p, supProfile("plain", 1)}}
	if volumeRollback(res, "dockerdata", &out) != 1 || !strings.Contains(out.String(), "no previous base") {
		t.Fatalf("rollback without previous: %s", out.String())
	}
	out.Reset()
	if volumeRollback(res, "toolcache", &out) != 1 || !strings.Contains(out.String(), "not a cloned volume") {
		t.Fatalf("unknown volume: %s", out.String())
	}
	be.SetFree(1 << 40)
	promote := func(content string) { // one generation: stage and make it active
		pool, err := openPool(be, cloneVolume(uri), nil, nil, nil) // fresh pool: no interval pending
		if err != nil {
			t.Fatal(err)
		}
		d, _ := pool.Clone(context.Background(), "gen")
		_ = os.WriteFile(filepath.Join(d, "f"), []byte(content), 0o644)
		if _, err := pool.Promote(context.Background(), "gen"); err != nil {
			t.Fatal(err)
		}
		_ = pool.Release("gen")
		if ok, err := pool.Swap(); !ok || err != nil {
			t.Fatalf("swap: %v %v", ok, err)
		}
	}
	promote("one")
	promote("two")
	out.Reset()
	if code := volumeRollback(&config.Resolved{Profiles: []config.Profile{p}}, "dockerdata", &out); code != 0 || !strings.Contains(out.String(), "every volume and profile") {
		t.Fatalf("rollback: %s", out.String())
	}
	if b, _ := os.ReadFile(filepath.Join(uri, "active", "f")); string(b) != "one" {
		t.Fatalf("rollback restores the first base, got %q", b)
	}
}

func TestKeptCaps(t *testing.T) {
	none := &config.Resolved{Profiles: []config.Profile{supProfile("a", 1)}}
	if keptCaps(none) != nil {
		t.Fatal("nothing privileged: no caps")
	}
	vol := supProfile("v", 1)
	vol.Config.Volumes = config.VolumesConfig{"shared": {HostPath: "/s"}}
	if got := capNames(keptCaps(&config.Resolved{Profiles: []config.Profile{vol}})); got != capNames(privdrop.VolumeCaps) {
		t.Fatalf("volumes: %s", got)
	}
	cl := supProfile("c", 1)
	cl.Config.Volumes = config.VolumesConfig{"anything": cloneVolumeAt("/c", "/data")}
	if got := capNames(keptCaps(&config.Resolved{Profiles: []config.Profile{vol, cl}})); got != capNames(privdrop.CloneCaps) {
		t.Fatalf("cloned volume: %s", got)
	}
}

type refPoolFake struct {
	ci.Pool
	checked []string
	err     error
	ref     ci.RunRef
}

func (f *refPoolFake) RunRef(context.Context, string, string, string) (ci.RunRef, error) {
	return f.ref, f.err
}
func (f *refPoolFake) CheckRefAccess(_ context.Context, o, r string) error {
	f.checked = append(f.checked, o+"/"+r)
	return f.err
}

func TestCheckRefRules(t *testing.T) {
	yes := true
	p := supProfile("a", 1)
	v := cloneVolume("/c")
	v.Source.Clone.Refresh.When = []config.RefreshRule{
		{Repo: `org/app\.web`, ProtectedRef: &yes},
		{Repo: "org/.*", Refs: []string{"refs/heads/main"}},
		{Repo: "org/plain"}, // no ref fields: not checked
	}
	p.Config.Volumes = config.VolumesConfig{"dockerdata": v}
	f := &refPoolFake{}
	if err := checkRefRules(context.Background(), p, f, discard()); err != nil {
		t.Fatal(err)
	}
	if strings.Join(f.checked, ",") != "org/app.web" {
		t.Fatalf("checked %v (literal repos with ref rules only)", f.checked)
	}
	f.err = errors.New("read workflow runs (App permission Actions: Read): 404")
	if err := checkRefRules(context.Background(), p, f, discard()); err == nil || !strings.Contains(err.Error(), "volumes.dockerdata.source.clone.refresh.when[0]") {
		t.Fatalf("missing permission fails preflight: %v", err)
	}
	if err := checkRefRules(context.Background(), p, &idlePool{}, discard()); err == nil || !strings.Contains(err.Error(), "can't report run refs") {
		t.Fatalf("driver without RefFacts: %v", err)
	}
	if checkRefRules(context.Background(), supProfile("plain", 1), &idlePool{}, discard()) != nil {
		t.Fatal("no cloned volume: nothing to check")
	}
}

// The ref lookup goes to the profile's CI pool with the job's run id.
func TestCloneVolRefLookup(t *testing.T) {
	f := &refPoolFake{ref: ci.RunRef{Ref: "refs/heads/main", Protected: true}}
	cv := &cloneVol{log: discard(), refs: f}
	ref, prot, fork, err := cv.refLookup(scaler.JobInfo{Repo: "org/app", WorkflowRunID: "42"})(context.Background())
	if err != nil || ref != "refs/heads/main" || !prot || fork {
		t.Fatalf("%s %v %v %v", ref, prot, fork, err)
	}
	if _, _, _, err := (&cloneVol{log: discard()}).refLookup(scaler.JobInfo{})(context.Background()); err == nil {
		t.Fatal("no ref source: error (never promote on unknown facts)")
	}
}

// recordLog: a logger that appends each record's message to lines.
func recordLog(lines *[]string) *slog.Logger { return slog.New(&lineHandler{lines: lines}) }

type lineHandler struct{ lines *[]string }

func (h *lineHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *lineHandler) Handle(_ context.Context, r slog.Record) error {
	*h.lines = append(*h.lines, r.Message)
	return nil
}
func (h *lineHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *lineHandler) WithGroup(string) slog.Handler      { return h }
