package resources

import (
	"os"
	"path/filepath"
	"testing"
)

// fixture: files as found on bbb-invoices for a runner container (2026-11-06).
func fixture(t *testing.T) (*Reader, string, int) {
	t.Helper()
	root := t.TempDir()
	cg := filepath.Join(root, "cg", "system.slice", "docker-abc.scope")
	proc := filepath.Join(root, "proc")
	files := map[string]string{
		filepath.Join(root, "cg", "cgroup.controllers"): "cpu io memory pids\n",
		filepath.Join(cg, "cpu.stat"):                   "usage_usec 3000000\nuser_usec 2000000\nsystem_usec 1000000\nnr_periods 10\nnr_throttled 2\nthrottled_usec 500000\n",
		filepath.Join(cg, "cpu.max"):                    "400000 100000\n",
		filepath.Join(cg, "cpu.pressure"):               "some avg10=0.00 avg60=0.00 avg300=0.00 total=1500000\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n",
		filepath.Join(cg, "memory.pressure"):            "some avg10=0.00 avg60=0.00 avg300=0.00 total=250000\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=100000\n",
		filepath.Join(cg, "io.pressure"):                "some avg10=0.00 avg60=0.00 avg300=0.00 total=346\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n",
		filepath.Join(cg, "memory.stat"):                "anon 71802880\nfile 3694592\nkernel 2240512\nsock 0\nshmem 4096\nfile_mapped 0\n",
		filepath.Join(cg, "memory.peak"):                "104857600\n",
		filepath.Join(cg, "memory.max"):                 "10737418240\n",
		filepath.Join(cg, "memory.events"):              "low 0\nhigh 0\nmax 3\noom 1\noom_kill 1\noom_group_kill 0\n",
		filepath.Join(cg, "io.stat"):                    "8:0 rbytes=21561344 wbytes=743317504 rios=3627 wios=2404 dbytes=0 dios=0\n",
		filepath.Join(proc, "partitions"):               "major minor  #blocks  name\n\n   8        0  629145600 sda\n   8        1  628095983 sda1\n",
		filepath.Join(proc, "42", "net", "dev"): "Inter-|   Receive                                                |  Transmit\n" +
			" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n" +
			"    lo:     500       5    0    0    0     0          0         0      500       5    0    0    0     0       0          0\n" +
			"  eth0:  200000     150    1    0    0     0          0         0    42000      90    0    0    0     0       0          0\n",
	}
	for p, c := range files {
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return &Reader{Root: filepath.Join(root, "cg"), Proc: proc}, cg, 42
}

func TestRead(t *testing.T) {
	r, cg, pid := fixture(t)
	if r.CgroupDir("abc") != cg {
		t.Fatalf("CgroupDir: %s", r.CgroupDir("abc"))
	}
	s, err := r.Read(cg, pid)
	if err != nil {
		t.Fatal(err)
	}
	check := func(name string, got, want float64) {
		t.Helper()
		if got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	check("cpu user", s.CPUUserSec, 2)
	check("cpu system", s.CPUSystemSec, 1)
	check("cpu throttled", s.CPUThrottledSec, 0.5)
	check("cpu limit", s.CPULimitCores, 4)
	check("psi cpu some", s.Pressure["cpu"]["some"], 1.5)
	check("psi memory full", s.Pressure["memory"]["full"], 0.1)
	check("mem anon", s.Memory["anon"], 71802880)
	check("mem shmem", s.Memory["shmem"], 4096)
	check("mem peak", s.MemPeak, 104857600)
	check("mem limit", s.MemLimit, 10737418240)
	check("oom kills", s.OOMKills, 1)
	check("io read bytes sda", s.IOBytes["sda"]["read"], 21561344)
	check("io write ops sda", s.IOOps["sda"]["write"], 2404)
	check("net rx bytes (no lo)", s.NetBytes["rx"], 200000)
	check("net tx packets", s.NetPackets["tx"], 90)
	check("net rx errors", s.NetErrors["rx"], 1)
}

func TestUnlimitedAndMissing(t *testing.T) {
	r, cg, _ := fixture(t)
	_ = os.WriteFile(filepath.Join(cg, "cpu.max"), []byte("max 100000\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cg, "memory.max"), []byte("max\n"), 0o644)
	s, err := r.Read(cg, 0)
	if err != nil {
		t.Fatal(err)
	}
	if s.CPULimitCores != 0 || s.MemLimit != 0 || len(s.NetBytes) != 0 {
		t.Fatalf("unlimited/no-net: %+v", s)
	}
	if _, err := r.Read(filepath.Join(r.Root, "system.slice", "docker-gone.scope"), 0); err == nil {
		t.Fatal("missing cgroup must error")
	}
	r2 := &Reader{Root: t.TempDir(), Proc: "/proc"}
	if _, err := r2.Read(filepath.Join(r2.Root, "x"), 0); err != ErrUnsupported {
		t.Fatalf("no cgroup v2: %v", err)
	}
}

func TestDirSize(t *testing.T) {
	d := t.TempDir()
	_ = os.WriteFile(filepath.Join(d, "a"), make([]byte, 64*1024), 0o644)
	_ = os.MkdirAll(filepath.Join(d, "s"), 0o755)
	_ = os.WriteFile(filepath.Join(d, "s", "b"), make([]byte, 32*1024), 0o644)
	_ = os.Symlink("/etc", filepath.Join(d, "link")) // not followed
	n, err := DirSize(d)
	if err != nil || n < 96*1024 || n > 1<<20 {
		t.Fatalf("DirSize = %d, %v", n, err)
	}
	if n, err := DirSize(filepath.Join(d, "missing")); n != 0 || err != nil {
		t.Fatal("missing dir must be 0")
	}
}

// Runners in runbox-runners*.slice (limits.* or resources.min) are found too.
func TestCgroupDirInRunnerSlice(t *testing.T) {
	root := t.TempDir()
	r := &Reader{Root: root, Proc: t.TempDir()}
	in := filepath.Join(root, "runbox.slice", "runbox-runners.slice", "runbox-runners-default.slice", "docker-sl1.scope")
	_ = os.MkdirAll(in, 0o755)
	if got := r.CgroupDir("sl1"); got != in {
		t.Fatalf("CgroupDir: %s", got)
	}
	if got := r.CgroupDir("gone"); got != filepath.Join(root, "system.slice", "docker-gone.scope") {
		t.Fatalf("unknown container must map to the system.slice path: %s", got)
	}
	_ = os.RemoveAll(in) // container gone: the cache must not keep a stale path
	if got := r.CgroupDir("sl1"); got != filepath.Join(root, "system.slice", "docker-sl1.scope") {
		t.Fatalf("stale cache: %s", got)
	}
}

// rfc GHA-017: a host runner's processes are in its unit, not in the idle
// scope of its network holder container.
func TestCgroupDirHostRunner(t *testing.T) {
	root := t.TempDir()
	r := &Reader{Root: root}
	id := "0123456789abcdef0123"
	holder := filepath.Join(root, "system.slice", "docker-"+id+".scope")
	unit := filepath.Join(root, "runbox.slice", "runbox-runners.slice", "runbox-runners-p.slice", HostUnit(id)+".service")
	for _, d := range []string{holder, unit} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.CgroupDir(id); got != unit {
		t.Fatalf("CgroupDir = %s, want the runner unit", got)
	}
	if HostUnit(id) != "runbox-host-runner-0123456789ab" {
		t.Fatal(HostUnit(id))
	}
	other := "fedcba9876543210"
	sc := filepath.Join(root, "system.slice", "docker-"+other+".scope")
	_ = os.MkdirAll(sc, 0o755)
	if got := r.CgroupDir(other); got != sc {
		t.Fatalf("container runner: %s", got)
	}
}
