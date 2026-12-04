//go:build linux

package host

import (
	"os"
	"strings"
	"testing"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

func TestUnitArgs(t *testing.T) {
	a := strings.Join(unitArgs(Unit{Name: "runbox-host-runner-abc", Slice: "runbox-runners-p.slice", NetPid: 77, Argv: []string{"/bin/gs", HelperArg, "/s.json"},
		Limits: runtime.ResourceLimits{CPUs: 2.5, MemoryMB: 4096, PidsLimit: 500, CPUShares: 2048, MemoryLowMB: 512}}), " ")
	for _, want := range []string{"--unit runbox-host-runner-abc.service", "--slice runbox-runners-p.slice", "-p DevicePolicy=closed",
		"-p DeviceAllow=/dev/null rwm", "-p KillMode=control-group", "-p MemoryMax=4096M", "-p MemorySwapMax=0", "-p CPUQuota=250%",
		"-p TasksMax=500", "-p CPUWeight=200", "-p MemoryLow=512M", "-E " + EnvNetPid + "=77 -- /bin/gs " + HelperArg + " /s.json"} {
		if !strings.Contains(a, want) {
			t.Errorf("missing %q in %s", want, a)
		}
	}
	if strings.Contains(a, "/dev/sd") || strings.Contains(a, "block-") {
		t.Fatal("a block device is allowed")
	}
	bare := strings.Join(unitArgs(Unit{Name: "u", Argv: []string{"x"}}), " ")
	if strings.Contains(bare, "--slice") || strings.Contains(bare, "MemoryMax") || strings.Contains(bare, "CPUQuota") {
		t.Fatalf("limits without config: %s", bare)
	}
}

func TestHelperArgs(t *testing.T) {
	if Helper(nil) != 64 {
		t.Fatal("usage")
	}
	t.Setenv(EnvNetPid, "")
	if Helper([]string{"/nope.json"}) != 70 {
		t.Fatal("stage 1 without the holder pid must fail")
	}
	t.Setenv(envStage, "2")
	if Helper([]string{"/nope.json"}) != 70 {
		t.Fatal("stage 2 without a spec must fail")
	}
	f := t.TempDir() + "/bad.json"
	_ = os.WriteFile(f, []byte("{"), 0o600)
	if Helper([]string{f}) != 70 {
		t.Fatal("bad spec")
	}
}

func TestControllers(t *testing.T) {
	if got := controllers("cpuset cpu io memory\n"); got != "+cpuset +cpu +io +memory" {
		t.Fatal(got)
	}
	if controllers("") != "" {
		t.Fatal("empty")
	}
}

func TestHostSysUnprivileged(t *testing.T) {
	var s HostSys
	if err := s.Unmount(t.TempDir() + "/not-mounted"); err != nil { // root or not (CI: uid 1001)
		t.Fatalf("unmount of nothing: %v", err)
	}
	if !mounted("/") || mounted(t.TempDir()) {
		t.Fatal("mounted()")
	}
	if s.UnitActive("runbox-host-runner-surely-not-a-unit") {
		t.Fatal("unknown unit active")
	}
	_ = s.Check() // environment-dependent; must not panic
}
