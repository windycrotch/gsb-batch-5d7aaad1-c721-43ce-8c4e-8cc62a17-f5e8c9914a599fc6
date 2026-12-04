package host

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/bigbadbyte/runbox/internal/resources"
	"github.com/bigbadbyte/runbox/internal/runtime/host/sandbox"
)

func writeSubids(t *testing.T, dir, uid, gid string) {
	t.Helper()
	for f, c := range map[string]string{"subuid": uid, "subgid": gid} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCheckSubuid(t *testing.T) {
	ok := "bbb:100000:65536\n" + SubuidLine() + "\n"
	cases := []struct {
		name, uid, gid, want string
	}{
		{"reserved in both", ok, ok, ""},
		{"missing in subgid", ok, "bbb:100000:65536\n", "/etc/subgid lacks"},
		{"missing in subuid", "", ok, "/etc/subuid lacks"},
		{"other entry overlaps", ok + "x:1879113728:10\n", ok, "overlaps"},
		{"wrong size is not ours", "runbox-host-runners:1879048192:65536\n", ok, "overlaps"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			writeSubids(t, dir, c.uid, c.gid)
			err := checkSubuidIn(dir)
			if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
	if err := checkSubuidIn(filepath.Join(t.TempDir(), "none")); err == nil || !strings.Contains(err.Error(), "install.sh") {
		t.Fatalf("no files: %v", err)
	}
}

func TestSubuidLineMatchesInstallScript(t *testing.T) {
	b, err := os.ReadFile("../../../deploy/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), SubuidLine()) {
		t.Fatalf("deploy/install.sh must reserve %q", SubuidLine())
	}
}

func usernsDir(t *testing.T) {
	t.Helper()
	old := Dir
	Dir = t.TempDir()
	t.Cleanup(func() { Dir = old })
}

func mkRunner(t *testing.T, name string) {
	t.Helper()
	if err := os.MkdirAll(runnerDir(name), 0o711); err != nil {
		t.Fatal(err)
	}
}

func TestClaimRange(t *testing.T) {
	usernsDir(t)
	mkRunner(t, "r1")
	mkRunner(t, "r2")
	r1, err := claimRange("r1")
	if err != nil || r1 != rangeOf(0) || r1.UIDBase != UsernsBase || r1.UIDSize != UsernsSize {
		t.Fatalf("r1: %+v %v", r1, err)
	}
	if again, _ := claimRange("r1"); again != r1 {
		t.Fatalf("r1 again: %+v (a runner keeps its range)", again)
	}
	if r2, _ := claimRange("r2"); r2 != rangeOf(1) {
		t.Fatalf("r2: %+v", r2)
	}
	if st, err := os.Stat(slotFile(0)); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("claim file: %v %v", st, err)
	}
	// a claim whose runner is gone (removed without cleanup) is taken over
	if err := os.RemoveAll(runnerDir("r1")); err != nil {
		t.Fatal(err)
	}
	mkRunner(t, "r3")
	if r3, _ := claimRange("r3"); r3 != rangeOf(0) {
		t.Fatalf("r3 should take r1's stale slot: %+v", r3)
	}
	releaseRange("r2")
	mkRunner(t, "r4")
	if r4, _ := claimRange("r4"); r4 != rangeOf(1) {
		t.Fatalf("r4 should reuse the released slot: %+v", r4)
	}
}

func TestClaimRangeFull(t *testing.T) {
	usernsDir(t)
	for i := 0; i < UsernsSlots; i++ {
		n := "r" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		mkRunner(t, n)
		if _, err := claimRange(n); err != nil {
			t.Fatal(err)
		}
	}
	mkRunner(t, "late")
	if _, err := claimRange("late"); err == nil || !strings.Contains(err.Error(), "all 64 ranges in use") {
		t.Fatalf("full: %v", err)
	}
}

// Two profiles start runners at the same time: never the same range.
func TestClaimRangeConcurrent(t *testing.T) {
	usernsDir(t)
	const n = 32
	got := make([]Range, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		name := "c" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		mkRunner(t, name)
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			r, err := claimRange(name)
			if err != nil {
				t.Error(err)
			}
			got[i] = r
		}(i, name)
	}
	wg.Wait()
	seen := map[int]bool{}
	for _, r := range got {
		if seen[r.UIDBase] {
			t.Fatalf("range %d handed out twice", r.UIDBase)
		}
		seen[r.UIDBase] = true
	}
}

func TestNetFields(t *testing.T) {
	e := newEngine()
	st := start{eng: e, s: spec("r1")}
	st.h.ID = "abc123"
	n, err := netFields(context.Background(), st)
	if err != nil || n.If != "eth0" || n.IP != "10.213.0.9" || n.PrefixLen != 24 || n.GW != "10.213.0.1" {
		t.Fatalf("netFields %+v %v", n, err)
	}
}

func TestResolvConf(t *testing.T) {
	if got := string(resolvConf([]string{"10.213.0.1", "1.1.1.1"})); got != "nameserver 10.213.0.1\nnameserver 1.1.1.1\n" {
		t.Fatalf("resolvConf %q", got)
	}
	// no runner DNS list: the host's upstreams (the firewall's rule)
	hostResolv(t, "192.0.2.10", "192.0.2.11")
	if got := string(resolvConf(nil)); got != "nameserver 192.0.2.10\nnameserver 192.0.2.11\n" {
		t.Fatalf("host upstreams: %q", got)
	}
	hostResolv(t)
	if got := resolvConf(nil); len(got) != 0 {
		t.Fatalf("no upstreams: %q", got)
	}
}

// A runner that would start without any DNS server is refused (it could
// never reach GitHub; the job would only be cancelled much later).
func TestStartRefusesNoDNS(t *testing.T) {
	for _, userns := range []bool{true, false} {
		b, _, _ := setup(t)
		hostResolv(t) // only loopback stubs on the host
		var im Images = noResolv{newEngine()}
		e := newEngine()
		b.eng = func() (Engine, Images, error) { return e, im, nil }
		b.SetUserns(Userns{Enabled: userns})
		_, err := b.Start(context.Background(), spec("r1"))
		if err == nil || !strings.Contains(err.Error(), "no DNS server") {
			t.Fatalf("userns=%v: %v", userns, err)
		}
		if _, err := os.Stat(runnerDir("r1")); !os.IsNotExist(err) {
			t.Fatalf("userns=%v: runner dir left behind: %v", userns, err)
		}
	}
}

type noResolv struct{ *fakeEngine }

func (noResolv) ResolvConf(context.Context, string) ([]byte, error) {
	return nil, os.ErrPermission
}

// A `user:` daemon can't read the holder's resolv.conf (Docker's data dir):
// the runner still gets its DNS servers (0.17.0 started it with none).
func TestResolvConfUnreadableHolder(t *testing.T) {
	setup(t)
	e, s := newEngine(), newSys()
	b := New(func() (Engine, Images, error) { return e, noResolv{e}, nil }, s, &Local{Sys: s, Self: "/x"})
	sp := spec("r1")
	sp.DNS = []string{"10.213.0.1", "9.9.9.9"}
	if _, err := b.Start(context.Background(), sp); err != nil {
		t.Fatal(err)
	}
	rc, _ := os.ReadFile(filepath.Join(runnerDir("r1"), "merged", "etc", "resolv.conf"))
	if string(rc) != "nameserver 10.213.0.1\nnameserver 9.9.9.9\n" {
		t.Fatalf("resolv.conf %q", rc)
	}
}

func TestUsernsPrepareChown(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("chown needs root")
	}
	usernsDir(t)
	ly := layout{runnerDir("r1")}
	if err := prepareDirs(ly); err != nil {
		t.Fatal(err)
	}
	p := Prepare{Runner: "r1", Spec: sandbox.Spec{Net: &sandbox.NetSpec{If: "eth0"}}}
	if err := usernsPrepare(ly, &p); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{ly.upper(), ly.work(), ly.docker()} {
		st, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if uid := st.Sys().(*syscall.Stat_t).Uid; int(uid) != UsernsBase {
			t.Fatalf("%s uid %d, want %d", d, uid, UsernsBase)
		}
	}
}

func usernsBackend(t *testing.T) (*Backend, *fakeSys) {
	t.Helper()
	b, _, sys := setup(t)
	b.SetUserns(Userns{Enabled: true})
	return b, sys
}

func readSpecFile(t *testing.T, runner string) sandbox.Spec {
	t.Helper()
	var sp sandbox.Spec
	raw, err := os.ReadFile(filepath.Join(runnerDir(runner), "sandbox.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &sp); err != nil {
		t.Fatal(err)
	}
	return sp
}

func TestStartUserns(t *testing.T) {
	b, sys := usernsBackend(t)
	ctx := context.Background()
	h, err := b.Start(ctx, spec("r1"))
	if err != nil {
		t.Fatal(err)
	}
	if u, ok := sys.units[resources.HostUnit(h.ID)]; !ok || u.Slice != "runbox-runners-p.slice" {
		t.Fatalf("unit %+v", u)
	}
	sp := readSpecFile(t, "r1")
	if sp.Userns == nil || *sp.Userns != (sandbox.UsernsSpec{UIDBase: UsernsBase, UIDSize: UsernsSize}) {
		t.Fatalf("userns %+v (the root side's first range)", sp.Userns)
	}
	if sp.Net == nil || sp.Net.If != "eth0" || sp.Net.IP != "10.213.0.9" || sp.Net.PrefixLen != 24 || sp.Net.GW != "10.213.0.1" {
		t.Fatalf("net %+v", sp.Net)
	}
	if !strings.Contains(sp.ResolvConf, "nameserver") {
		t.Fatalf("spec resolv.conf %q", sp.ResolvConf)
	}
	if len(sys.mounts) != 0 {
		t.Fatalf("userns: the helper mounts the overlay at start, not PrepareRoot: %v", sys.mounts)
	}
	if err := b.Remove(ctx, h, "p/ci"); err != nil {
		t.Fatal(err)
	}
	if _, held := slotOf("r1"); held {
		t.Fatal("range not released on cleanup")
	}
}

// The runner's files stay root's: the spec carries the JIT config.
func TestRunnerFilesPrivate(t *testing.T) {
	for _, userns := range []bool{false, true} {
		b, _, _ := setup(t)
		b.SetUserns(Userns{Enabled: userns})
		if _, err := b.Start(context.Background(), spec("r1")); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"sandbox.json", "lower", "holder"} {
			st, err := os.Stat(filepath.Join(runnerDir("r1"), f))
			if err != nil || st.Mode().Perm() != 0o600 {
				t.Fatalf("userns=%v %s: %v %v, want 0600", userns, f, st.Mode().Perm(), err)
			}
		}
		for _, d := range []string{Dir, filepath.Join(Dir, "runners"), runnerDir("r1")} {
			st, err := os.Stat(d)
			if err != nil || st.Mode().Perm() != 0o711 {
				t.Fatalf("userns=%v %s: %v %v, want 0711 (traversable, not listable)", userns, d, st.Mode().Perm(), err)
			}
		}
	}
}

// The daemon can't choose the range or switch userns: the root side decides.
func TestLocalIgnoresRequestedUserns(t *testing.T) {
	b, _, sys := setup(t) // userns off at the root side
	local := b.root.(*Local)
	sp := sandbox.Spec{Root: runnerDir("r1") + "/merged", Argv: []string{"/e"},
		Userns: &sandbox.UsernsSpec{UIDBase: 0, UIDSize: 1 << 30}}
	if err := local.MakeDirs("r1"); err != nil {
		t.Fatal(err)
	}
	if err := local.UnpackImage(testImageID, strings.NewReader(string(tarball(t, []tarEntry{{name: "etc/", dir: true}})))); err != nil {
		t.Fatal(err)
	}
	if err := local.PrepareRoot(Prepare{Runner: "r1", ImageID: testImageID, Spec: sp}); err != nil {
		t.Fatal(err)
	}
	if got := readSpecFile(t, "r1"); got.Userns != nil {
		t.Fatalf("requested userns kept: %+v", got.Userns)
	}
	if len(sys.mounts) != 1 {
		t.Fatal("without userns the overlay is mounted by PrepareRoot")
	}
	// userns on: the root side's range, not the requested one
	local.Userns = true
	sp.Net = &sandbox.NetSpec{If: "eth0", IP: "10.0.0.2", PrefixLen: 24, GW: "10.0.0.1"}
	if err := local.PrepareRoot(Prepare{Runner: "r1", ImageID: testImageID, Spec: sp}); err != nil {
		t.Fatal(err)
	}
	if got := readSpecFile(t, "r1"); got.Userns == nil || got.Userns.UIDBase != UsernsBase || got.Userns.UIDSize != UsernsSize {
		t.Fatalf("range %+v", got.Userns)
	}
}

func TestUsernsNeedsNet(t *testing.T) {
	usernsDir(t)
	ly := layout{runnerDir("r1")}
	if err := usernsPrepare(ly, &Prepare{Runner: "r1"}); err == nil || !strings.Contains(err.Error(), "network") {
		t.Fatalf("no net: %v", err)
	}
}

func TestNetPid(t *testing.T) {
	b, sys := usernsBackend(t)
	ctx := context.Background()
	h, err := b.Start(ctx, spec("r1"))
	if err != nil {
		t.Fatal(err)
	}
	_ = sys
	if p, _ := b.Pid(ctx, h); p != 777 {
		t.Fatalf("no netpid yet: the holder's pid, got %d", p)
	}
	if err := os.WriteFile(netpidFile(runnerDir("r1")), []byte("4321\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if p, _ := b.Pid(ctx, h); p != 4321 {
		t.Fatalf("netpid: got %d", p)
	}
	// a file inside the runner's root (job-writable) is not used
	if err := os.WriteFile(filepath.Join(runnerDir("r1"), "upper", "netpid"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if p, _ := b.Pid(ctx, h); p != 4321 {
		t.Fatalf("netpid from the runner's root: got %d", p)
	}
	if err := os.WriteFile(netpidFile(runnerDir("r1")), []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.root.NetPid("r1"); err == nil {
		t.Fatal("pid 1 accepted")
	}
}

func TestCapabilitiesUserns(t *testing.T) {
	e, s := newEngine(), newSys()
	b := New(func() (Engine, Images, error) { return e, e, nil }, s, &Local{Sys: s, Self: "/x"})
	if got := b.Capabilities().Isolation; got != "process" {
		t.Fatalf("without userns: %q", got)
	}
	b.SetUserns(Userns{Enabled: true})
	if got := b.Capabilities().Isolation; got != "container+userns" {
		t.Fatalf("with userns: %q", got)
	}
	if !b.root.(*Local).Userns {
		t.Fatal("SetUserns must reach a local root side")
	}
}

// Hosts set up by 0.2x reserve the block for gha-host-runners: accepted
// (the owner name is only a label for the range) (rfc RBX-001).
func TestSubuidAcceptsLegacyOwner(t *testing.T) {
	if err := checkSubidFile("subuid", "root:100000:65536\ngha-host-runners:1879048192:4194304\n"); err != nil {
		t.Fatal(err)
	}
	if err := checkSubidFile("subuid", "runbox-host-runners:1879048192:4194304\n"); err != nil {
		t.Fatal(err)
	}
	if SubuidLine() != "runbox-host-runners:1879048192:4194304" {
		t.Fatal(SubuidLine())
	}
}
