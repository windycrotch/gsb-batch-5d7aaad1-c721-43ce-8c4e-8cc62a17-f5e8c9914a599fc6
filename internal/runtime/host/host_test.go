package host

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bigbadbyte/runbox/internal/resources"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/runtime/docker"
	"github.com/bigbadbyte/runbox/internal/runtime/host/sandbox"
)

// fakeEngine is the Docker side: holders and an image.
type fakeEngine struct {
	mu       sync.Mutex
	holders  map[string]runtime.Container // id -> holder
	owners   map[string]string
	exports  int
	startErr error
	labels   map[string]string
}

func newEngine() *fakeEngine {
	return &fakeEngine{holders: map[string]runtime.Container{}, owners: map[string]string{},
		labels: map[string]string{labelRuntimes: "sysbox-runc,runc,host"}}
}

func (e *fakeEngine) StartHolder(_ context.Context, backend string, s runtime.RunnerSpec, dockerDir string) (string, error) {
	if e.startErr != nil {
		return "", e.startErr
	}
	if _, err := os.Stat(dockerDir); err != nil { // Docker: "invalid mount config" for a missing bind source
		return "", errors.New("invalid mount config: bind source " + dockerDir + " does not exist")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	id := fmt.Sprintf("%064x", len(e.holders)+1) // hex like Docker's ids
	e.holders[id] = runtime.Container{Handle: runtime.Handle{Backend: backend, ID: id}, Name: s.Name, Running: true}
	e.owners[id] = s.Owner
	return id, nil
}

func (e *fakeEngine) Owned(_ context.Context, id, owner string) (string, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.holders[id]
	if !ok {
		return "", false, nil
	}
	if e.owners[id] != owner {
		return "", true, errors.New("refusing to remove: not a runner of " + owner)
	}
	return c.Name, true, nil
}

func (e *fakeEngine) RunnerName(_ context.Context, id string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if c, ok := e.holders[id]; ok {
		return c.Name, nil
	}
	return "", errors.New("no such container")
}

func (e *fakeEngine) Remove(_ context.Context, id, _ string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.holders, id)
	return nil
}

func (e *fakeEngine) List(_ context.Context, owner string) ([]runtime.Container, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []runtime.Container
	for id, c := range e.holders {
		if e.owners[id] == owner {
			out = append(out, c)
		}
	}
	out = append(out, runtime.Container{Handle: runtime.Handle{Backend: "sysbox-runc", ID: "other"}, Name: "container-runner", Running: true})
	return out, nil
}

func (e *fakeEngine) Pid(_ context.Context, id string) (int, error) {
	if _, ok := e.holders[id]; !ok {
		return 0, errors.New("no holder")
	}
	return 777, nil
}

func (e *fakeEngine) ContainerIP(context.Context, string, string) (netip.Addr, error) {
	return netip.MustParseAddr("10.213.0.9"), nil
}

func (e *fakeEngine) NetworkConfig(context.Context, string) (netip.Addr, int, error) {
	return netip.MustParseAddr("10.213.0.1"), 24, nil
}

func (e *fakeEngine) InspectImage(_ context.Context, img string) (docker.ImageInfo, error) {
	if img == "missing" {
		return docker.ImageInfo{}, errors.New("no such image")
	}
	return docker.ImageInfo{ID: "sha256:" + testImageID, Env: []string{"PATH=/usr/bin", "A=image"}, Entrypoint: []string{"/usr/bin/tini", "--", "/e"}, Labels: e.labels}, nil
}

func (e *fakeEngine) ExportImage(_ context.Context, _ string, w io.Writer) error {
	e.mu.Lock()
	e.exports++
	e.mu.Unlock()
	_, err := w.Write(tarball(t0, []tarEntry{{name: "etc/", dir: true}, {name: "etc/os-release", body: "x"}, {name: "usr/bin/tini", body: "#!", mode: 0o755}}))
	return err
}

func (e *fakeEngine) ResolvConf(context.Context, string) ([]byte, error) {
	return []byte("nameserver 10.213.0.1\n"), nil
}

var t0 *testing.T

const testImageID = "abc0000000000000000000000000000000000000000000000000000000000000"

// fakeSys records mounts and units.
type fakeSys struct {
	mu      sync.Mutex
	mounts  map[string]bool
	units   map[string]Unit
	stopErr error
}

func newSys() *fakeSys { return &fakeSys{mounts: map[string]bool{}, units: map[string]Unit{}} }

func (s *fakeSys) MountOverlay(_, _, _, target string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mounts[target] = true
	return os.MkdirAll(filepath.Join(target, "etc"), 0o755)
}

func (s *fakeSys) Unmount(target string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.mounts, target)
	return nil
}

func (s *fakeSys) StartUnit(u Unit) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.units[u.Name] = u
	return 4242, nil
}

func (s *fakeSys) StopUnit(name string) error {
	if s.stopErr != nil {
		return s.stopErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.units, name)
	return nil
}

func (s *fakeSys) UnitActive(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.units[name]
	return ok
}

func (s *fakeSys) Check() error { return nil }

// counts reads the fake's state under its lock (the helper serves from
// another goroutine).
func (s *fakeSys) counts() (units, mounts int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.units), len(s.mounts)
}

func setup(t *testing.T) (*Backend, *fakeEngine, *fakeSys) {
	t.Helper()
	t0 = t
	old := Dir
	Dir = t.TempDir()
	t.Cleanup(func() { Dir = old })
	hostResolv(t, "192.0.2.53") // never the test machine's
	e, s := newEngine(), newSys()
	b := New(func() (Engine, Images, error) { return e, e, nil }, s, &Local{Sys: s, Self: "/usr/local/bin/gha-scaleset"})
	return b, e, s
}

// hostResolv fixes the host's upstream resolvers (tests must not depend on
// the machine: CI runners list only Docker's 127.0.0.11).
func hostResolv(t *testing.T, ips ...string) {
	t.Helper()
	old := hostDNS
	hostDNS = func() []netip.Addr {
		var out []netip.Addr
		for _, s := range ips {
			out = append(out, netip.MustParseAddr(s))
		}
		return out
	}
	t.Cleanup(func() { hostDNS = old })
}

func spec(name string) runtime.RunnerSpec {
	s := runtime.RunnerSpec{Image: "runner:1", Network: "gha-ci", Env: map[string]string{"A": "runner", "JIT": "x"},
		Mounts:   []runtime.VolumeMount{{Source: "/srv/s", Target: "/mnt/shared", Env: "RUNNER_SHARED_DIR"}},
		JobSlots: []runtime.JobSlot{{Kind: "repo", Slot: "/srv/r/.slots/" + name, Mount: "/mnt/repo"}}}
	s.Name, s.Owner, s.Slice, s.MemoryMB = name, "p/ci", "runbox-runners-p.slice", 2048
	return s
}

func TestStartRemoveLifecycle(t *testing.T) {
	b, e, sys := setup(t)
	ctx := context.Background()
	h, err := b.Start(ctx, spec("r1"))
	if err != nil {
		t.Fatal(err)
	}
	unit := resources.HostUnit(h.ID)
	u, ok := sys.units[unit]
	if !ok || u.Slice != "runbox-runners-p.slice" || u.NetPid != 777 || u.Limits.MemoryMB != 2048 ||
		strings.Join(u.Argv, " ") != "/usr/local/bin/gha-scaleset "+HelperArg+" "+filepath.Join(runnerDir("r1"), "sandbox.json") {
		t.Fatalf("unit %+v", u)
	}
	var sp sandbox.Spec
	raw, _ := os.ReadFile(filepath.Join(runnerDir("r1"), "sandbox.json"))
	if err := json.Unmarshal(raw, &sp); err != nil {
		t.Fatal(err)
	}
	envs := strings.Join(sp.Env, " ")
	if sp.Hostname != "r1" || !strings.Contains(envs, "A=runner") || strings.Contains(envs, "A=image") || !strings.Contains(envs, "PATH=/usr/bin") ||
		!strings.Contains(envs, "RUNNER_SHARED_DIR=/mnt/shared") || !strings.Contains(envs, "RUNNER_REPO_DIR=/mnt/repo") {
		t.Fatalf("env %v", sp.Env)
	}
	if len(sp.Binds) != 3 || sp.Binds[0].Target != "/var/lib/docker" || !sp.Binds[2].Slave {
		t.Fatalf("binds %+v", sp.Binds)
	}
	for d, want := range map[string]os.FileMode{"upper": 0o755, "merged": 0o755, "work": 0o700} {
		if st, err := os.Stat(filepath.Join(runnerDir("r1"), d)); err != nil || st.Mode().Perm() != want {
			t.Fatalf("%s mode %v %v (the runner's / must be listable)", d, st.Mode().Perm(), err)
		}
	}
	if rc, _ := os.ReadFile(filepath.Join(runnerDir("r1"), "merged", "etc", "resolv.conf")); string(rc) != "nameserver 10.213.0.1\n" {
		t.Fatalf("resolv.conf %q", rc)
	}
	// inventory: only host runners, running while the unit is
	cs, _ := b.List(ctx, "p/ci")
	if len(cs) != 1 || !cs[0].Running || cs[0].Backend != Name {
		t.Fatalf("list %+v", cs)
	}
	if p, _ := b.Pid(ctx, h); p != 777 {
		t.Fatal("pid")
	}
	if a, _ := b.Addr(ctx, h, "gha-ci"); a.String() != "10.213.0.9" {
		t.Fatal("addr")
	}
	_ = os.WriteFile(filepath.Join(runnerDir("r1"), "merged", "phases"), []byte("x 1"), 0o644)
	if got, err := b.ReadFile(ctx, h, "/phases"); err != nil || string(got) != "x 1" {
		t.Fatalf("readfile %q %v", got, err)
	}
	// someone else's owner key: refused, nothing touched
	if err := b.Remove(ctx, h, "q/ci"); err == nil || !sys.UnitActive(unit) {
		t.Fatalf("foreign remove: %v", err)
	}
	if err := b.Remove(ctx, h, "p/ci"); err != nil {
		t.Fatal(err)
	}
	if sys.UnitActive(unit) || len(sys.mounts) != 0 || len(e.holders) != 0 {
		t.Fatalf("not cleaned: units=%v mounts=%v holders=%v", sys.units, sys.mounts, e.holders)
	}
	if _, err := os.Stat(runnerDir("r1")); !os.IsNotExist(err) {
		t.Fatal("runner dir left")
	}
	if err := b.Remove(ctx, h, "p/ci"); err != nil { // gone: no error
		t.Fatal(err)
	}
	if _, err := b.ReadFile(ctx, h, "/x"); !errors.Is(err, runtime.ErrNotFound) {
		t.Fatalf("readfile of a removed runner: %v", err)
	}
}

func TestRootfsUnpackedOnce(t *testing.T) {
	b, e, _ := setup(t)
	ctx := context.Background()
	for _, n := range []string{"a", "b"} {
		if _, err := b.Start(ctx, spec(n)); err != nil {
			t.Fatal(err)
		}
	}
	if e.exports != 1 {
		t.Fatalf("exports %d, want 1 (cached per image id)", e.exports)
	}
	st, err := os.Stat(filepath.Join(Dir, "rootfs", testImageID, "usr", "bin", "tini"))
	if err != nil || st.Mode().Perm() != 0o755 {
		t.Fatalf("unpacked rootfs: %v %v", st, err)
	}
}

func TestStartFailuresCleanUp(t *testing.T) {
	b, e, sys := setup(t)
	ctx := context.Background()
	s := spec("r1")
	s.Image = "missing"
	if _, err := b.Start(ctx, s); err == nil {
		t.Fatal("missing image accepted")
	}
	e.startErr = errors.New("no ip left")
	if _, err := b.Start(ctx, spec("r2")); err == nil || len(sys.mounts) != 0 {
		t.Fatalf("holder failure: %v mounts=%v", err, sys.mounts)
	}
	if _, err := os.Stat(runnerDir("r2")); !os.IsNotExist(err) {
		t.Fatal("runner dir left after a failed start")
	}
}

func TestPreflightAndCapabilities(t *testing.T) {
	b, e, _ := setup(t)
	c := b.Capabilities()
	if c.Isolation != runtime.IsolationProcess || c.LiveVolumes || c.DiskCap || !c.DaemonRoot || !c.NestedNamespaces {
		t.Fatalf("caps %+v", c)
	}
	if b.Name() != "host" || b.InventoryScope() != "docker" {
		t.Fatal("name/scope")
	}
	err := b.Preflight(context.Background(), runtime.PreflightSpec{Image: "runner:1"})
	if os.Geteuid() != 0 {
		if err == nil || !strings.Contains(err.Error(), "runner starts need root") {
			t.Fatalf("non-root preflight: %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	e.labels = map[string]string{labelRuntimes: "sysbox-runc"}
	if err := b.Preflight(context.Background(), runtime.PreflightSpec{Image: "runner:1"}); err == nil {
		t.Fatal("image without host accepted")
	}
}

func TestWaitEndsWithUnit(t *testing.T) {
	b, _, sys := setup(t)
	h, _ := b.Start(context.Background(), spec("w"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.Wait(ctx, h); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait while active: %v", err)
	}
	_ = sys.StopUnit(resources.HostUnit(h.ID))
	if err := b.Wait(context.Background(), h); err != nil {
		t.Fatal(err)
	}
}

type tarEntry struct {
	name, body, link string
	dir, symlink     bool
	mode             int64
}

func tarball(t *testing.T, es []tarEntry) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range es {
		h := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: tar.TypeReg}
		if e.mode != 0 {
			h.Mode = e.mode
		}
		switch {
		case e.dir:
			h.Typeflag, h.Mode, h.Size = tar.TypeDir, 0o755, 0
		case e.symlink:
			h.Typeflag, h.Linkname, h.Size = tar.TypeSymlink, e.link, 0
		case e.link != "":
			h.Typeflag, h.Linkname, h.Size = tar.TypeLink, e.link, 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(e.body))
	}
	_ = tw.Close()
	return buf.Bytes()
}

func TestUntarStaysInside(t *testing.T) {
	ok := []tarEntry{{name: "a/", dir: true}, {name: "a/f", body: "1", mode: 0o4755}, {name: "a/l", symlink: true, link: "/etc/passwd"},
		{name: "a/h", link: "a/f"}}
	dst := t.TempDir()
	if err := untar(bytes.NewReader(tarball(t, ok)), dst); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(filepath.Join(dst, "a/f")); st.Mode()&os.ModeSetuid == 0 {
		t.Fatal("setuid lost")
	}
	if l, _ := os.Readlink(filepath.Join(dst, "a/l")); l != "/etc/passwd" {
		t.Fatal("symlink")
	}
	for name, bad := range map[string][]tarEntry{
		"dotdot":          {{name: "../x", body: "1"}},
		"through symlink": {{name: "s", symlink: true, link: "/tmp"}, {name: "s/evil", body: "1"}},
		"hardlink out":    {{name: "h", link: "../../etc/shadow"}},
	} {
		d := t.TempDir()
		err := untar(bytes.NewReader(tarball(t, bad)), d)
		if name == "dotdot" || name == "hardlink out" {
			// cleaned into the root: allowed, but must land inside
			if _, statErr := os.Stat(filepath.Join(filepath.Dir(d), "x")); statErr == nil {
				t.Fatalf("%s escaped", name)
			}
			continue
		}
		if err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestEnvOrder(t *testing.T) {
	got := env([]string{"PATH=/bin", "A=1"}, spec("n"))
	if got[0] != "PATH=/bin" || got[1] != "A=runner" || got[len(got)-3] != "HOSTNAME=n" || got[len(got)-2] != envConfined+"=1" ||
		got[len(got)-1] != legacyEnvConfined+"=1" {
		t.Fatalf("env %v", got)
	}
}

func TestPruneRootfs(t *testing.T) {
	_, _, _ = setup(t)
	root := filepath.Join(Dir, "rootfs")
	mk := func(id string) string {
		p := filepath.Join(root, id)
		_ = os.MkdirAll(p, 0o755)
		_ = os.WriteFile(filepath.Join(p, ".complete"), nil, 0o644)
		return p
	}
	old, used, mid, cur := mk("old"), mk("used"), mk("mid"), mk("cur")
	past := func(p string, d int) {
		ts := time.Now().Add(-time.Duration(d) * time.Hour)
		_ = os.Chtimes(filepath.Join(p, ".complete"), ts, ts)
	}
	past(old, 3)
	past(used, 4)
	past(mid, 1)
	r := filepath.Join(Dir, "runners", "x")
	_ = os.MkdirAll(r, 0o755)
	_ = os.WriteFile(filepath.Join(r, "lower"), []byte(used+"\n"), 0o600)
	pruneRootfs(cur, 2)
	for p, want := range map[string]bool{old: false, used: true, mid: true, cur: true} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s kept=%v, want %v", filepath.Base(p), err == nil, want)
		}
	}
}

func TestEntrypointOverride(t *testing.T) {
	b, _, _ := setup(t)
	s := spec("ep")
	s.Entrypoint = []string{"/bin/sleep", "60"}
	if _, err := b.Start(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(runnerDir("ep"), "sandbox.json"))
	var sp sandbox.Spec
	_ = json.Unmarshal(raw, &sp)
	if strings.Join(sp.Argv, " ") != "/bin/sleep 60" {
		t.Fatalf("argv %v", sp.Argv)
	}
}

// rfc GHA-026 runner.sticky on host: the second runner of a key starts
// from the first one's upper and docker dirs; another image drops them;
// reset drops them.
func TestStickyHost(t *testing.T) {
	b, _, _ := setup(t)
	ctx := context.Background()
	s := spec("st1")
	s.Sticky = "p/ci"
	h, err := b.Start(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(runnerDir("st1"), "upper", "kept"), []byte("1"), 0o644)
	_ = os.WriteFile(filepath.Join(runnerDir("st1"), "docker", "img"), []byte("1"), 0o644)
	if err := b.Remove(ctx, h, "p/ci"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(Dir, "sticky", "p_ci", "upper", "kept")); err != nil {
		t.Fatalf("state not kept: %v", err)
	}
	s2 := spec("st2")
	s2.Sticky = "p/ci"
	if _, err := b.Start(ctx, s2); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"upper/kept", "docker/img"} {
		if _, err := os.Stat(filepath.Join(runnerDir("st2"), f)); err != nil {
			t.Fatalf("%s not restored: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(Dir, "sticky", "p_ci", "upper")); err == nil {
		t.Fatal("state still in sticky/: two runners could use it")
	}
	if err := b.StickyReset(ctx, "p/ci"); err != nil {
		t.Fatal(err)
	}
	// built on another image: dropped at the next start
	_ = os.MkdirAll(filepath.Join(Dir, "sticky", "p_ci", "upper"), 0o755)
	_ = os.WriteFile(filepath.Join(Dir, "sticky", "p_ci", "upper", "old"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(Dir, "sticky", "p_ci", "base"), []byte("other\n"), 0o600)
	s3 := spec("st3")
	s3.Sticky = "p/ci"
	if _, err := b.Start(ctx, s3); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(runnerDir("st3"), "upper", "old")); err == nil {
		t.Fatal("state of another image restored")
	}
	if StickyKey("p/CI") != "p_ci" {
		t.Fatal("key")
	}
	if err := (&Local{}).StickyReset("../x"); err == nil {
		t.Fatal("bad key accepted")
	}
}
