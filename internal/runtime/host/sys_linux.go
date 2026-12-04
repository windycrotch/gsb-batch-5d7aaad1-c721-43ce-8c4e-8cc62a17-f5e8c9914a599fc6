//go:build linux

package host

import (
	"errors"
	"fmt"
	"github.com/bigbadbyte/runbox/internal/brand"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// HostSys implements Sys with mount(2) and systemd-run/systemctl.
type HostSys struct{}

// MountOverlay mounts an overlay (lower read-only, upper/work per runner).
func (HostSys) MountOverlay(lower, upper, work, target string) error {
	data := "lowerdir=" + lower + ",upperdir=" + upper + ",workdir=" + work
	if err := unix.Mount("overlay", target, "overlay", 0, data); err != nil {
		return fmt.Errorf("overlay %s: %w", target, err)
	}
	return nil
}

// Unmount detaches target and everything under it (no error if nothing is
// mounted).
func (HostSys) Unmount(target string) error {
	if !mounted(target) {
		return nil
	}
	err := unix.Unmount(target, unix.MNT_DETACH)
	if err == nil || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOENT) {
		return nil
	}
	return err
}

// mounted reports whether target is a mount point (/proc/self/mountinfo).
func mounted(target string) bool {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return true // can't tell: try to unmount
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) > 4 && f[4] == target {
			return true
		}
	}
	return false
}

// devicesAllowed: what a runner may open (the sandbox's /dev); systemd's
// device eBPF filter denies the rest, also nodes a job creates with mknod.
var devicesAllowed = []string{"/dev/null rwm", "/dev/zero rwm", "/dev/full rwm", "/dev/random rwm", "/dev/urandom rwm",
	"/dev/tty rwm", "/dev/net/tun rwm", "char-pts rwm"}

// unitArgs: systemd-run arguments for u (a transient service: it survives
// a daemon restart, KillMode=control-group stops the whole tree).
func unitArgs(u Unit) []string {
	a := []string{"--unit", u.Name + ".service", "--quiet", "--collect", "--no-block",
		"-p", "Type=exec", "-p", "KillMode=control-group", "-p", "Delegate=yes",
		"-p", "DevicePolicy=closed", "-p", "TasksMax=infinity", "-p", "LimitNOFILE=1048576"}
	for _, d := range devicesAllowed {
		a = append(a, "-p", "DeviceAllow="+d)
	}
	if u.Slice != "" {
		a = append(a, "--slice", u.Slice)
	}
	l := u.Limits
	if l.MemoryMB > 0 {
		a = append(a, "-p", "MemoryMax="+strconv.FormatInt(l.MemoryMB, 10)+"M", "-p", "MemorySwapMax=0")
	}
	if l.CPUs > 0 {
		a = append(a, "-p", "CPUQuota="+strconv.Itoa(int(l.CPUs*100))+"%")
	}
	if l.PidsLimit > 0 {
		a = append(a, "-p", "TasksMax="+strconv.FormatInt(l.PidsLimit, 10))
	}
	if l.CPUShares > 0 {
		a = append(a, "-p", "CPUWeight="+strconv.FormatInt(max(1, min(10000, l.CPUShares*100/1024)), 10))
	}
	if l.MemoryLowMB > 0 {
		a = append(a, "-p", "MemoryLow="+strconv.FormatInt(l.MemoryLowMB, 10)+"M")
	}
	// the helper joins the holder's network namespace itself
	a = append(a, "-E", EnvNetPid+"="+strconv.Itoa(u.NetPid), "--")
	return append(a, u.Argv...)
}

// EnvNetPid passes the holder's pid to the helper. No 0.2x fallback: the
// unit is transient without Restart=, so a running one already read its
// environment with the binary that started it.
const EnvNetPid = brand.EnvPrefix + "HOST_RUNNER_NETPID"

// StartUnit starts u and returns its main pid.
func (HostSys) StartUnit(u Unit) (int, error) {
	if out, err := exec.Command("systemd-run", unitArgs(u)...).CombinedOutput(); err != nil {
		return 0, fmt.Errorf("systemd-run %s: %w: %s", u.Name, err, strings.TrimSpace(string(out)))
	}
	for i := 0; i < 50; i++ {
		out, _ := exec.Command("systemctl", "show", "-P", "MainPID", u.Name+".service").Output()
		if pid, _ := strconv.Atoi(strings.TrimSpace(string(out))); pid > 0 {
			return pid, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return 0, fmt.Errorf("unit %s did not start", u.Name)
}

// StopUnit stops the unit (all its processes) and waits for it.
func (HostSys) StopUnit(name string) error {
	out, err := exec.Command("systemctl", "stop", name+".service").CombinedOutput()
	if err != nil && !strings.Contains(string(out), "not loaded") {
		return fmt.Errorf("systemctl stop %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	_ = exec.Command("systemctl", "reset-failed", name+".service").Run()
	return nil
}

// UnitActive reports whether the unit is active or activating.
func (HostSys) UnitActive(name string) bool {
	out, _ := exec.Command("systemctl", "is-active", name+".service").Output()
	s := strings.TrimSpace(string(out))
	return s == "active" || s == "activating" || s == "deactivating"
}

// Check: systemd-run present, overlayfs available, cgroup v2.
func (HostSys) Check() error {
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return errors.New("systemd-run not found (host runners are systemd services)")
	}
	b, err := os.ReadFile("/proc/filesystems")
	if err != nil || !strings.Contains(string(b), "\toverlay\n") {
		_ = exec.Command("modprobe", "overlay").Run()
		if b, _ = os.ReadFile("/proc/filesystems"); !strings.Contains(string(b), "\toverlay\n") {
			return errors.New("overlayfs not available")
		}
	}
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		return errors.New("cgroup v2 needed")
	}
	return nil
}
