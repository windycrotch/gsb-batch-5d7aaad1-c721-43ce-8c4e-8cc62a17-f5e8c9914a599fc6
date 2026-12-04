//go:build linux

package diskimg

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSysLoopDevOf(t *testing.T) {
	setup(t)
	mi := strings.Join([]string{
		"36 35 98:0 / /srv/other rw - ext4 /dev/loop1 rw",
		"37 35 98:0 / /srv/plain rw shared:1 - ext4 /dev/sda1 rw",
		"38 35 98:0 / /srv/img rw shared:2 - ext4 /dev/loop7 rw",
		"garbage",
	}, "\n")
	if err := os.WriteFile(mountsFile, []byte(mi), 0o644); err != nil {
		t.Fatal(err)
	}
	if dev, err := sysLoopDevOf("/srv/img"); err != nil || dev != "/dev/loop7" {
		t.Fatalf("got %q %v", dev, err)
	}
	if _, err := sysLoopDevOf("/srv/plain"); err == nil {
		t.Fatal("non-loop source accepted as a loop device")
	}
	if _, err := sysLoopDevOf("/srv/none"); err == nil || !strings.Contains(err.Error(), "no loop device mounted on /srv/none") {
		t.Fatalf("err = %v", err)
	}
	mountsFile = filepath.Join(t.TempDir(), "missing")
	if _, err := sysLoopDevOf("/srv/img"); err == nil {
		t.Fatal("unreadable mountinfo not reported")
	}
}

// The syscall helpers need CAP_SYS_ADMIN; unprivileged they must fail cleanly
// (and never touch a real device).
func TestSysHelpersFailUnprivileged(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("would perform real mounts as root")
	}
	dir := t.TempDir()
	if err := sysUnmount(dir); err == nil || !strings.Contains(err.Error(), "unmount "+dir) {
		t.Fatalf("sysUnmount: %v", err)
	}
	if err := sysRefreshCapacity(filepath.Join(dir, "nope")); err == nil {
		t.Fatal("sysRefreshCapacity on a missing device succeeded")
	}
	reg := filepath.Join(dir, "regular")
	if err := os.WriteFile(reg, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sysRefreshCapacity(reg); err == nil {
		t.Fatal("LOOP_SET_CAPACITY on a regular file succeeded")
	}
	if f, err := os.OpenFile("/dev/loop-control", os.O_RDWR, 0); err == nil {
		f.Close()
		t.Log("loop-control is accessible: skipping sysMountLoop (would allocate a real loop device)")
		return
	}
	if err := sysMountLoop(reg, dir, FS{Name: "ext4"}, true); err == nil || !strings.Contains(err.Error(), "/dev/loop-control") {
		t.Fatalf("sysMountLoop: %v", err)
	}
}

func TestSystem(t *testing.T) {
	out, err := System("sh", "-c", "printf hello")
	if err != nil || out != "hello" {
		t.Fatalf("%q %v", out, err)
	}
	out, err = System("sh", "-c", "echo oops; exit 3")
	if err == nil || out != "oops\n" || !strings.Contains(err.Error(), "sh -c echo oops; exit 3") || !strings.Contains(err.Error(), ": oops") {
		t.Fatalf("%q %v", out, err)
	}
}

func TestSysLoopDirectIO(t *testing.T) {
	d := t.TempDir()
	prev := sysBlock
	sysBlock = d
	t.Cleanup(func() { sysBlock = prev })
	if err := os.MkdirAll(filepath.Join(d, "loop3", "loop"), 0o755); err != nil {
		t.Fatal(err)
	}
	for v, want := range map[string]bool{"1\n": true, "0\n": false} {
		_ = os.WriteFile(filepath.Join(d, "loop3", "loop", "dio"), []byte(v), 0o644)
		if got, err := sysLoopDirectIO("/dev/loop3"); err != nil || got != want {
			t.Fatalf("%q: %v %v", v, got, err)
		}
	}
	if _, err := sysLoopDirectIO("/dev/loop4"); err == nil {
		t.Fatal("missing device")
	}
	if err := sysSetLoopDirectIO(filepath.Join(d, "nope")); err == nil {
		t.Fatal("missing device node")
	}
}

// No_COW only applies on btrfs; on other file systems (tmp: usually ext4
// or tmpfs) it is a no-op, not an error.
func TestSysNoCOWElsewhere(t *testing.T) {
	f := filepath.Join(t.TempDir(), "x.img")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sysNoCOW(f); err != nil {
		t.Fatalf("non-btrfs: %v", err)
	}
	if err := sysNoCOW(f + ".missing"); err == nil {
		t.Fatal("missing file")
	}
}

func TestMountFlags(t *testing.T) {
	base := uintptr(unix.MS_NODEV | unix.MS_NOSUID)
	if mountFlags(FS{}, false) != base {
		t.Fatal("nodev,nosuid always")
	}
	if mountFlags(FS{NoAtime: true}, true) != base|unix.MS_NOEXEC|unix.MS_NOATIME {
		t.Fatal("noexec + noatime")
	}
}
