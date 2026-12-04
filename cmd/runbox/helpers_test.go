package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/metrics"
	"github.com/bigbadbyte/runbox/internal/privdrop"
	"github.com/bigbadbyte/runbox/internal/resources"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/scaler"
	"github.com/bigbadbyte/runbox/internal/testutil"
)

func goos() string { return goruntime.GOOS }

// fixturePaths points the per-runner metrics host paths (and the cgroup
// reader) at empty temp dirs, so no test reads the real /var/lib or /proc.
// The cgroup v2 probe is kept: newResMetrics' enabled path depends on it.
func fixturePaths(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	old := []string{sysboxDockerRoot, dockerContainersRoot, procRoot, dockerVolumesRoot}
	oldReader := cgroupReader
	sysboxDockerRoot = filepath.Join(root, "sysbox")
	dockerContainersRoot = filepath.Join(root, "containers")
	procRoot = filepath.Join(root, "proc")
	dockerVolumesRoot = filepath.Join(root, "volumes")
	cgroupReader = &resources.Reader{Root: filepath.Join(root, "cgroup"), Proc: procRoot}
	t.Cleanup(func() {
		sysboxDockerRoot, dockerContainersRoot, procRoot, dockerVolumesRoot = old[0], old[1], old[2], old[3]
		cgroupReader = oldReader
	})
	return root
}

func TestNewResMetricsDisabled(t *testing.T) {
	log, buf := bufLogger()
	if newResMetrics(nil, testutil.NewFake(), config.MetricsConfig{RunLabels: true}, log) != nil {
		t.Fatal("metrics off (nil recorder) = no resource metrics")
	}
	old := cgroupV2Probe
	cgroupV2Probe = filepath.Join(t.TempDir(), "missing")
	t.Cleanup(func() { cgroupV2Probe = old })
	rec := metrics.New("test")
	if newResMetrics(rec, testutil.NewFake(), config.MetricsConfig{}, log) != nil || buf.String() != "" {
		t.Fatalf("no cgroup v2: nil, and silent without runLabels/perRun: %q", buf.String())
	}
	if newResMetrics(rec, testutil.NewFake(), config.MetricsConfig{PerRun: config.PerRunMetrics{Enabled: true}}, log) != nil ||
		!strings.Contains(buf.String(), "need per-runner metrics") {
		t.Fatalf("perRun without cgroup v2 must warn: %q", buf.String())
	}
	if strings.Join(rec.Segments(), ",") != "core,go" {
		t.Fatalf("no segments may be added: %v", rec.Segments())
	}
	// all methods are nil-safe
	var m *resMetrics
	m.track(metrics.ProfileID{Profile: "a", ScaleSet: "b"}, nil)
	m.diskLoop(context.Background())
	if m.beforeRemove(metrics.ProfileID{}) != nil {
		t.Fatal("nil resMetrics must give no hook")
	}
}

// The enabled path (needs cgroup v2 on the test host): segments, perRun
// state file, scaler source, before-remove hook forgetting the pid.
func TestNewResMetricsEnabled(t *testing.T) {
	if !cgroupV2Host() {
		t.Skip("no cgroup v2 on this host")
	}
	fixturePaths(t)
	state := t.TempDir()
	t.Setenv("STATE_DIRECTORY", state)
	rec := metrics.New("test")
	rt := testutil.NewFake()
	mc := config.MetricsConfig{PerRun: config.PerRunMetrics{Enabled: true, MaxRuns: 5, TTL: config.Duration{Duration: time.Hour}}}
	log, buf := bufLogger()
	m := newResMetrics(rec, rt, mc, log)
	if m == nil {
		t.Fatal("cgroup v2 + recorder: resource metrics expected")
	}
	if got := strings.Join(rec.Segments(), ","); got != "core,go,per_run,runners" {
		t.Fatalf("segments %s", got)
	}
	if !strings.Contains(buf.String(), filepath.Join(state, "per-run-metrics.json")) {
		t.Fatalf("perRun state path not under stateDir: %s", buf.String())
	}
	// a scaler with one runner, tracked as a source
	t.Setenv("STATE_DIRECTORY", t.TempDir())
	d := &daemon{log: discard()}
	d.shared.res = m
	p := testProfile("acme", "acme-ci")
	sc := startOne(t, d, rt, p, nil, 1)
	m.track(metricsID(p), sc)
	src := scalerSource{id: metricsID(p), sc: sc}
	if id := src.Profile(); id != metricsID(p) {
		t.Fatalf("source profile %+v", id)
	}
	snaps := src.RunnerSnapshots()
	if len(snaps) != 1 || snaps[0].Container != "cid-1" || snaps[0].Name != rt.Started[0].Name {
		t.Fatalf("snapshots %+v", snaps)
	}
	_ = scrape(t, rec) // collect through the registered segment
	// pid is cached by lookupPid and forgotten by beforeRemove
	if pid, err := m.lookupPid(rt)(context.Background(), "cid-1"); pid != 4242 || err != nil {
		t.Fatal(pid, err)
	}
	hook := m.beforeRemove(metricsID(p))
	hook(scaler.RunnerInfo{Name: "r", Container: "cid-1", Job: scaler.JobInfo{Repo: "o/r", Job: "build"}})
	m.mu.Lock()
	_, cached := m.pid["cid-1"]
	m.mu.Unlock()
	if cached {
		t.Fatal("beforeRemove must forget the pid")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.diskLoop(ctx) // one refresh, then stops
}

func TestLookupPidCaches(t *testing.T) {
	rt := testutil.NewFake()
	m := &resMetrics{pid: map[string]int{}}
	look := m.lookupPid(rt)
	if _, err := look(context.Background(), "missing"); err == nil || len(m.pid) != 0 {
		t.Fatalf("unknown container: %v %v", err, m.pid)
	}
	m.pid["cid-9"] = 77 // cached: the runtime is not asked
	if p, err := look(context.Background(), "cid-9"); p != 77 || err != nil {
		t.Fatal(p, err)
	}
	id, _ := rt.Start(context.Background(), testSpec())
	if p, err := look(context.Background(), id.ID); p != 4242 || err != nil || m.pid[id.ID] != 4242 {
		t.Fatalf("runtime pid not cached: %d %v %v", p, err, m.pid)
	}
}

func TestSnapshotAndOptions(t *testing.T) {
	r := scaler.RunnerInfo{Name: "n", Container: "c", Job: scaler.JobInfo{Repo: "o/r", Workflow: "ci.yml", Job: "j", RunID: "u", WorkflowRunID: "42", Event: "push"}}
	s := snapshot(r)
	if s.Name != "n" || s.Container != "c" || s.Repo != "o/r" || s.Workflow != "ci.yml" || s.Job != "j" || s.RunID != "u" || s.WorkflowRunID != "42" || s.Event != "push" {
		t.Fatalf("snapshot %+v", s)
	}
	o := metricsOptions(config.MetricsConfig{Exemplars: true, NativeHistograms: true, RunLabels: true})
	if o != (metrics.Options{Exemplars: true, NativeHistograms: true, RunLabels: true}) {
		t.Fatalf("options %+v", o)
	}
	if metricsOptions(config.MetricsConfig{}) != (metrics.Options{}) {
		t.Fatal("all off")
	}
}

// Disk dirs of a runner from fixture paths: Sysbox dir wins over a bind of
// /var/lib/docker from config.v2.json; upperdir from the init pid's mountinfo.
func TestRunnerDiskDirs(t *testing.T) {
	root := fixturePaths(t)
	id := "abc"
	if d := runnerDiskDirs(id); len(d) != 0 || runnerDockerDir(id) != "" {
		t.Fatalf("nothing on disk: %+v", d)
	}
	// disk image: /var/lib/docker bound from <image>/docker
	img := filepath.Join(root, "img", "docker")
	_ = os.MkdirAll(img, 0o755)
	cfgDir := filepath.Join(dockerContainersRoot, id)
	_ = os.MkdirAll(cfgDir, 0o755)
	cfg, _ := json.Marshal(map[string]any{"MountPoints": map[string]any{
		"/work":           map[string]string{"Source": root, "Destination": "/work"},
		"/var/lib/docker": map[string]string{"Source": img, "Destination": "/var/lib/docker"},
	}})
	_ = os.WriteFile(filepath.Join(cfgDir, "config.v2.json"), cfg, 0o600)
	if got := runnerDockerDir(id); got != img {
		t.Fatalf("disk image docker dir: %q", got)
	}
	if mountSourceOf(id, "/nope") != "" || mountSourceOf("other", "/var/lib/docker") != "" {
		t.Fatal("no such mount / container")
	}
	// runc runner (rfc GHA-017): /var/lib/docker is an anonymous local volume
	vol := filepath.Join(dockerVolumesRoot, "v1", "_data")
	_ = os.MkdirAll(vol, 0o755)
	cfg, _ = json.Marshal(map[string]any{"MountPoints": map[string]any{
		"/var/lib/docker": map[string]string{"Source": "", "Destination": "/var/lib/docker", "Type": "volume", "Name": "v1", "Driver": "local"},
	}})
	_ = os.WriteFile(filepath.Join(cfgDir, "config.v2.json"), cfg, 0o600)
	if got := runnerDockerDir(id); got != vol {
		t.Fatalf("volume docker dir: %q", got)
	}
	_ = os.WriteFile(filepath.Join(cfgDir, "config.v2.json"), []byte("{bad"), 0o600)
	if mountSourceOf(id, "/var/lib/docker") != "" {
		t.Fatal("bad json")
	}
	// Sysbox per-container dir
	sb := filepath.Join(sysboxDockerRoot, id)
	_ = os.MkdirAll(sb, 0o755)
	// writable layer: cgroup procs -> pid -> mountinfo overlay upperdir
	cg := filepath.Join(cgroupReader.Root, "system.slice", "docker-"+id+".scope")
	_ = os.MkdirAll(filepath.Join(cg, "init.scope"), 0o755)
	_ = os.WriteFile(filepath.Join(cg, "init.scope", "cgroup.procs"), []byte("123\n456\n"), 0o600)
	_ = os.MkdirAll(filepath.Join(procRoot, "123"), 0o755)
	mi := "22 1 0:21 / /proc rw - proc proc rw\n" +
		"30 1 0:50 / / rw,relatime - overlay overlay rw,lowerdir=/l,upperdir=/var/lib/docker/overlay2/x/diff,workdir=/w\n"
	_ = os.WriteFile(filepath.Join(procRoot, "123", "mountinfo"), []byte(mi), 0o600)
	d := runnerDiskDirs(id)
	if len(d) != 2 || d[0] != (metrics.DiskDir{Mount: "/var/lib/docker", Path: sb}) || d[1] != (metrics.DiskDir{Mount: "/", Path: "/var/lib/docker/overlay2/x/diff"}) {
		t.Fatalf("disk dirs %+v", d)
	}
	if runnerDockerDir(id) != sb {
		t.Fatal("sysbox dir must win")
	}
	// fallbacks: procs directly in the scope; bad pid; no overlay root
	_ = os.RemoveAll(filepath.Join(cg, "init.scope"))
	_ = os.WriteFile(filepath.Join(cg, "cgroup.procs"), []byte("123"), 0o600)
	if upperDir(id) != "/var/lib/docker/overlay2/x/diff" {
		t.Fatal("cgroup.procs fallback")
	}
	_ = os.WriteFile(filepath.Join(procRoot, "123", "mountinfo"), []byte("22 1 0:21 / /proc rw - proc proc rw\n"), 0o600)
	if upperDir(id) != "" {
		t.Fatal("no overlay root")
	}
	_ = os.WriteFile(filepath.Join(cg, "cgroup.procs"), []byte("x"), 0o600)
	if upperDir(id) != "" {
		t.Fatal("bad pid")
	}
	_ = os.WriteFile(filepath.Join(cg, "cgroup.procs"), []byte("999"), 0o600)
	if upperDir(id) != "" {
		t.Fatal("pid without mountinfo")
	}
	if upperDir("none") != "" {
		t.Fatal("no cgroup")
	}
}

func TestRootPhaseHelpers(t *testing.T) {
	a, b, c := testProfile("a", "a"), testProfile("b", "b"), testProfile("c", "c")
	c.Config.Run.Network = "other"
	res := &config.Resolved{Profiles: []config.Profile{a, b, c}}
	if got := strings.Join(networks(res), ","); got != "gha-ci,other" {
		t.Fatalf("networks %s", got)
	}
	if _, _, err := runnerNetwork(context.Background(), nil, res, true); err == nil || !strings.Contains(err.Error(), "gha-ci,other") {
		t.Fatalf("two networks must be refused before Docker is asked: %v", err)
	}
	// no limits, no min: no slices
	if limitsUsed(res) || profileSlices(res) != nil {
		t.Fatal("no limits: no slices")
	}
	if sl, err := setupSlices(res, discard()); sl != nil || err != nil {
		t.Fatalf("setupSlices without limits: %v %v", sl, err)
	}
	for name, mut := range map[string]func(r *config.Resolved){
		"root cpus":   func(r *config.Resolved) { r.Limits.CPUs = 4 },
		"root memory": func(r *config.Resolved) { r.Limits.MemoryMB = 1024 },
		"prof cpus":   func(r *config.Resolved) { r.Profiles[1].Config.Limits.CPUs = 1 },
		"prof memory": func(r *config.Resolved) { r.Profiles[1].Config.Limits.MemoryMB = 1 },
		"min":         func(r *config.Resolved) { r.Profiles[2].Config.Run.Resources.Min.MemoryMB = 1 },
	} {
		r := &config.Resolved{Profiles: []config.Profile{testProfile("a", "a"), testProfile("b.x", "b"), testProfile("c", "c")}}
		mut(r)
		sl := profileSlices(r)
		if !limitsUsed(r) || len(sl) != 3 || sl["a"] != "runbox-runners-a.slice" || sl["b.x"] != "runbox-runners-b_x.slice" {
			t.Errorf("%s: slices %v", name, sl)
		}
	}
	// volume caps: only what needs privileged mounts after setup
	none := &config.Resolved{Profiles: []config.Profile{testProfile("a", "a")}}
	if needsVolumeCaps(none) {
		t.Fatal("no volumes, no disk: no caps")
	}
	for name, v := range map[string]func(p *config.Profile){
		"repo":   func(p *config.Profile) { p.Config.Volumes = config.VolumesConfig{"repo": {HostPath: "/r", Mode: "rx"}} },
		"shared": func(p *config.Profile) { p.Config.Volumes = config.VolumesConfig{"shared": {HostPath: "/s"}} },
		"extra":  func(p *config.Profile) { p.Config.Volumes = config.VolumesConfig{"tools": {HostPath: "/t"}} },
		"disk":   func(p *config.Profile) { p.Config.Run.Resources.Max.DiskMB = 10 },
		"clone": func(p *config.Profile) {
			p.Config.Volumes = config.VolumesConfig{"dockerdata": {MountPath: "/var/lib/docker", Source: config.VolumeSource{Clone: &config.CloneSource{URI: "/c"}}}}
		},
	} {
		p := testProfile("a", "a")
		v(&p)
		if !needsVolumeCaps(&config.Resolved{Profiles: []config.Profile{p}}) {
			t.Errorf("%s needs volume caps", name)
		}
	}
	if capNames(nil) != "none" {
		t.Fatal("no caps")
	}
	if goos() == "linux" {
		if got := capNames(privdrop.VolumeCaps); got != "chown,dac_override,sys_ptrace,sys_admin" {
			t.Fatalf("cap names %s", got)
		}
		// rfc GHA-032: snapshotting a root-owned clone needs CAP_FOWNER
		// (found live on bbb-invoices: EPERM from BTRFS_IOC_SNAP_CREATE_V2)
		if got := capNames(privdrop.CloneCaps); got != "chown,dac_override,fowner,sys_ptrace,sys_admin" {
			t.Fatalf("clone cap names %s", got)
		}
	}
	if got := strings.Join(dedupe([]string{"a", "", "b", "a", "c", "b"}), ","); got != "a,b,c" {
		t.Fatalf("dedupe %s", got)
	}
	if dedupe(nil) != nil {
		t.Fatal("dedupe nil")
	}
	im := runnerDisk{sizeMB: 512}.img("gha-x-1")
	if im.File != filepath.Join(diskRoot(), "gha-x-1.img") || im.Mount != filepath.Join(diskRoot(), "gha-x-1") || im.SizeMB != 512 {
		t.Fatalf("disk image %+v", im)
	}
}

func TestRootPhaseNotRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("as root")
	}
	t.Setenv("RUNBOX_DROPPED", "")
	res := &config.Resolved{User: "nobody", Profiles: []config.Profile{testProfile("a", "a")}}
	res.Limits.MemoryMB = 100
	if sl, err := rootPhase(context.Background(), nil, res, discard(), false); sl != nil || err != nil {
		t.Fatalf("not root: %v %v", sl, err)
	}
	if code, dropped := dropPrivileges(res, discard(), "x", nil); code != 0 || dropped {
		t.Fatal("not root: no drop")
	}
	if code, dropped := dropPrivileges(&config.Resolved{}, discard(), "x", nil); code != 0 || dropped {
		t.Fatal("no user: no drop")
	}
	if err := setupDirs(&config.Resolved{}); err != nil {
		t.Fatal("no user: nothing to create")
	}
	if err := setupDirs(&config.Resolved{User: "no-such-user-gha-test"}); err == nil {
		t.Fatal("unknown user must fail")
	}
	logCaps(discard()) // not the child: no-op
	t.Setenv("RUNBOX_DROPPED", "1")
	if sl, err := rootPhase(context.Background(), nil, res, discard(), false); err != nil || sl["a"] != "runbox-runners-a.slice" {
		t.Fatalf("child: slices from config: %v %v", sl, err)
	}
	log, buf := bufLogger()
	logCaps(log)
	if goos() == "linux" && !strings.Contains(buf.String(), "running unprivileged") {
		t.Fatalf("child logs its caps: %s", buf.String())
	}
}

func TestIODevice(t *testing.T) {
	dev, err := ioDevice(t.TempDir())
	if err != nil || !strings.Contains(dev, ":") {
		t.Fatalf("ioDevice: %q %v", dev, err)
	}
	if _, err := ioDevice(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing path")
	}
}

func TestHostProbes(t *testing.T) {
	_ = bfqAvailable() // depends on the host; must not fail
	n, ok := memAvailableMB()
	if goos() == "linux" && (!ok || n <= 0) {
		t.Fatalf("MemAvailable: %d %v", n, ok)
	}
	if n, ok := meminfo("NoSuchKey:"); n != 0 || ok {
		t.Fatal("unknown meminfo key")
	}
	if _, ok := freeDiskMB(filepath.Join(t.TempDir(), "missing")); ok {
		t.Fatal("missing dir")
	}
	if s := needShort(scaler.Capacity{CPUs: 2, MemoryMB: 2, DiskMB: 2}, scaler.Capacity{CPUs: 1, MemoryMB: 1, DiskMB: 1}); strings.Join(s, ",") != "cpus,memory,disk" {
		t.Fatalf("needShort %v", s)
	}
}

func TestStateDirAndLogger(t *testing.T) {
	t.Setenv("STATE_DIRECTORY", "/run/x-state")
	if stateDir() != "/run/x-state" {
		t.Fatal("STATE_DIRECTORY wins")
	}
	// (the /var/lib/gha-scaleset fallback is not exercised: it would touch the host)
	stdout := captureStdout(t, func() {
		newLogger("debug", "json").Debug("hello", "k", "v")
		newLogger("warn", "text").Info("hidden")
		newLogger("bogus", "").Info("plain")
	})
	if !strings.Contains(stdout, `"msg":"hello"`) || strings.Contains(stdout, "hidden") || !strings.Contains(stdout, "msg=plain") {
		t.Fatalf("logger output:\n%s", stdout)
	}
}

func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() { b, _ := io.ReadAll(r); done <- string(b) }()
	defer func() { os.Stdout = old }()
	f()
	w.Close()
	os.Stdout = old
	return <-done
}

func TestWarnDeprecations(t *testing.T) {
	_ = config.Deprecations() // clear
	config.RenameDeprecatedArgs([]string{"--gateway.enabled", "true"})
	log, buf := bufLogger()
	warnDeprecations(log)
	if !strings.Contains(buf.String(), "deprecated config") || !strings.Contains(buf.String(), "--gateway.enabled") {
		t.Fatalf("deprecation not warned: %s", buf.String())
	}
	if len(config.Deprecations()) != 0 {
		t.Fatal("notes are consumed")
	}
}

// runCacheMode -key prints one resolved value (scripts) and exits 0; an
// unknown key exits 2 (subprocess: fatalConfig exits).
func TestRunCacheModeKey(t *testing.T) {
	if k := os.Getenv("GHA_TEST_CACHEKEY"); k != "" {
		res := &config.Resolved{RegistryCache: config.RegistryCacheConfig{Listen: "10.0.0.1:5500", Dir: "/d"}}
		os.Exit(runCacheMode(res, mode{cache: true, cacheKey: k}))
	}
	run := func(key string) (string, int) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRunCacheModeKey$")
		cmd.Env = append(os.Environ(), "GHA_TEST_CACHEKEY="+key)
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return string(out), ee.ExitCode()
		}
		return string(out), 0
	}
	if out, code := run("registryCache.port"); code != 0 || strings.TrimSpace(out) != "5500" {
		t.Fatalf("port: %d %q", code, out)
	}
	if out, code := run("gateway.dir"); code != 0 || strings.TrimSpace(out) != "/d" {
		t.Fatalf("old key name: %d %q", code, out)
	}
	if out, code := run("nope"); code != 2 || !strings.Contains(out, "unknown registry cache key") {
		t.Fatalf("unknown key: %d %q", code, out)
	}
}

// runCacheMode in-process: the storage step as non-root and the service
// with registryCache disabled both exit 1.
func TestRunCacheModeErrors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("as root the storage step would change the host")
	}
	res := &config.Resolved{LogLevel: "error"}
	var code int
	captureStdout(t, func() {
		code = runCacheMode(res, mode{cache: true, storage: true, storageOwner: "nobody"})
	})
	if code != 1 {
		t.Fatalf("storage as non-root: exit %d", code)
	}
	captureStdout(t, func() { code = runCacheMode(res, mode{cache: true}) })
	if code != 1 {
		t.Fatalf("disabled registry cache: exit %d", code)
	}
}

func testSpec() runtime.RunnerSpec { return runtime.RunnerSpec{Name: "x", Owner: "o/s"} }

func TestLookupPidWithoutPidSource(t *testing.T) {
	m := &resMetrics{pid: map[string]int{}}
	f := testutil.NewFake()
	id, _ := f.Start(context.Background(), testSpec())
	if _, err := m.lookupPid(testutil.Minimal{F: f})(context.Background(), id.ID); err == nil || !strings.Contains(err.Error(), "has no host pids") {
		t.Fatalf("minimal backend: %v", err)
	}
}
