package diskimg

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeX struct {
	calls []string
	mi    string // mountinfo file
}

func (f *fakeX) run(name string, args ...string) (string, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	switch name {
	case "mount":
		b, _ := os.ReadFile(f.mi)
		_ = os.WriteFile(f.mi, append(b, []byte("1 2 0:1 / "+args[len(args)-1]+" rw - ext4 /dev/loop9 rw\n")...), 0o644)
	case "umount":
		b, _ := os.ReadFile(f.mi)
		var keep []string
		for _, l := range strings.Split(string(b), "\n") {
			if l != "" && !strings.Contains(l, " "+args[len(args)-1]+" ") {
				keep = append(keep, l)
			}
		}
		_ = os.WriteFile(f.mi, []byte(strings.Join(keep, "\n")), 0o644)
	case "losetup":
		if args[0] == "-j" {
			return "/dev/loop9: [2049]:12 (" + args[1] + ")\n", nil
		}
	}
	return "", nil
}

func setup(t *testing.T) (*fakeX, Image) {
	d := t.TempDir()
	f := &fakeX{mi: filepath.Join(d, "mountinfo")}
	_ = os.WriteFile(f.mi, nil, 0o644)
	mountsFile = f.mi
	mountLoop = func(file, dir string, fs FS, noexec bool) error {
		o := "nodev,nosuid"
		if noexec {
			o += ",noexec"
		}
		if fs.NoAtime {
			o += ",noatime"
		}
		if fs.MountData != "" {
			o += "," + fs.MountData
		}
		_, err := f.run("mount", "-t", fs.Name, "-o", "loop,"+o, file, dir)
		return err
	}
	unmount = func(dir string) error { _, err := f.run("umount", dir); return err }
	loopDevOf = func(string) (string, error) { return "/dev/loop9", nil }
	refreshCapacity = func(dev string) error { _, err := f.run("losetup", "-c", dev); return err }
	loopDirectIO = func(string) (bool, error) { return false, nil }
	setLoopDirectIO = func(dev string) error { _, err := f.run("losetup", "--direct-io=on", dev); return err }
	noCOW = func(string) error { return nil }
	t.Cleanup(func() {
		mountsFile = "/proc/self/mountinfo"
		mountLoop, unmount, loopDevOf, refreshCapacity = sysMountLoop, sysUnmount, sysLoopDevOf, sysRefreshCapacity
		loopDirectIO, setLoopDirectIO, noCOW = sysLoopDirectIO, sysSetLoopDirectIO, sysNoCOW
	})
	return f, Image{File: filepath.Join(d, "img", "r.img"), Mount: filepath.Join(d, "mnt"), SizeMB: 64}
}

func TestEnsureCreateKeepGrowShrink(t *testing.T) {
	f, im := setup(t)
	if a, err := Ensure(f.run, im); err != nil || a != "created" {
		t.Fatalf("create: %s %v", a, err)
	}
	if st, _ := os.Stat(im.File); st.Size() != 64<<20 {
		t.Fatalf("size %d", st.Size())
	}
	joined := strings.Join(f.calls, "\n")
	if !strings.Contains(joined, "mkfs.ext4") || !strings.Contains(joined, "mount -t ext4 -o loop,nodev,nosuid") || strings.Contains(joined, "fallocate") {
		t.Fatalf("calls:\n%s", joined)
	}
	f.calls = nil
	if a, err := Ensure(f.run, im); err != nil || a != "kept" || len(f.calls) != 0 {
		t.Fatalf("idempotent: %s %v %v", a, err, f.calls)
	}
	im.SizeMB = 128
	if a, err := Ensure(f.run, im); err != nil || a != "grown" {
		t.Fatalf("grow: %s %v", a, err)
	}
	if !strings.Contains(strings.Join(f.calls, "\n"), "resize2fs /dev/loop9") {
		t.Fatalf("grow calls: %v", f.calls)
	}
	im.SizeMB = 32
	if _, err := Ensure(f.run, im); err == nil || !strings.Contains(err.Error(), "shrinking") {
		t.Fatalf("shrink: %v", err)
	}
	if err := Remove(f.run, im); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(im.File); !os.IsNotExist(err) {
		t.Fatal("image not removed")
	}
	if mounted(im.Mount) {
		t.Fatal("still mounted")
	}
	if err := Remove(f.run, im); err != nil {
		t.Fatal("remove must be idempotent")
	}
}

func TestPreallocateNoExec(t *testing.T) {
	f, im := setup(t)
	im.Preallocate, im.NoExec = true, true
	if _, err := Ensure(f.run, im); err != nil {
		t.Fatal(err)
	}
	j := strings.Join(f.calls, "\n")
	if !strings.Contains(j, "fallocate -l 67108864") || !strings.Contains(j, "loop,nodev,nosuid,noexec") {
		t.Fatalf("calls:\n%s", j)
	}
	if _, err := Ensure(f.run, Image{File: im.File, Mount: im.Mount}); err == nil {
		t.Fatal("size 0 accepted")
	}
}

// DirectIO: already on = no ioctl; off = switched online and re-read; a
// kernel refusal is "off", not an error (the image still works).
func TestDirectIO(t *testing.T) {
	f, _ := setup(t)
	on := true
	loopDirectIO = func(string) (bool, error) { return on, nil }
	if ok, err := DirectIO("/srv/img/"); !ok || err != nil || len(f.calls) != 0 {
		t.Fatalf("already on: %v %v %v", ok, err, f.calls)
	}
	on = false
	setLoopDirectIO = func(dev string) error { on = true; _, err := f.run("losetup", "--direct-io=on", dev); return err }
	if ok, err := DirectIO("/srv/img"); !ok || err != nil || strings.Join(f.calls, ",") != "losetup --direct-io=on /dev/loop9" {
		t.Fatalf("switched: %v %v %v", ok, err, f.calls)
	}
	on = false
	setLoopDirectIO = func(string) error { return errors.New("invalid argument") }
	if ok, err := DirectIO("/srv/img"); ok || err != nil {
		t.Fatalf("refused: %v %v", ok, err)
	}
	loopDevOf = func(string) (string, error) { return "", errors.New("no loop device") }
	if _, err := DirectIO("/srv/img"); err == nil {
		t.Fatal("not a loop mount")
	}
}

// btrfs images (cloned volumes): mkfs.btrfs, discard=async, online grow
// with btrfs filesystem resize; the file is marked No_COW first.
func TestBtrfsImage(t *testing.T) {
	f, im := setup(t)
	var nocow []string
	noCOW = func(p string) error { nocow = append(nocow, p); return nil }
	im.FS = "btrfs"
	if _, err := Ensure(f.run, im); err != nil {
		t.Fatal(err)
	}
	j := strings.Join(f.calls, "\n")
	if !strings.Contains(j, "mkfs.btrfs -q -f "+im.File) || !strings.Contains(j, "mount -t btrfs -o loop,nodev,nosuid,noatime,discard=async") || strings.Contains(j, "mkfs.ext4") {
		t.Fatalf("calls:\n%s", j)
	}
	if len(nocow) != 1 || nocow[0] != im.File {
		t.Fatalf("No_COW before mkfs: %v", nocow)
	}
	f.calls = nil
	im.SizeMB = 128
	if _, err := Ensure(f.run, im); err != nil {
		t.Fatal(err)
	}
	if j := strings.Join(f.calls, "\n"); !strings.Contains(j, "btrfs filesystem resize max "+filepath.Clean(im.Mount)) || strings.Contains(j, "resize2fs") {
		t.Fatalf("grow:\n%s", j)
	}
	noCOW = func(string) error { return errors.New("EPERM") }
	_ = Remove(f.run, im)
	if _, err := Ensure(f.run, im); err == nil {
		t.Fatal("a failing No_COW fails the create")
	}
	if _, err := os.Stat(im.File); !os.IsNotExist(err) {
		t.Fatal("failed create leaves no image")
	}
}

func TestFSRegistry(t *testing.T) {
	for _, n := range []string{"ext4", "btrfs"} {
		if fs, err := lookupFS(n); err != nil || fs.Name != n || fs.Mkfs("f")[0] != "mkfs."+n {
			t.Fatalf("%s: %+v %v", n, fs, err)
		}
	}
	if _, err := lookupFS("xfs"); err == nil || !strings.Contains(err.Error(), "have: btrfs, ext4") {
		t.Fatalf("unknown: %v", err)
	}
	f, im := setup(t)
	im.FS = "xfs"
	if _, err := Ensure(f.run, im); err == nil || len(f.calls) != 0 {
		t.Fatalf("unknown fs must fail before touching anything: %v %v", err, f.calls)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("duplicate must panic")
		}
	}()
	RegisterFS(FS{Name: "ext4"})
}

// Grow: only a mounted, existing image; grows file + loop + file system;
// equal = kept; smaller refused; never creates or mounts.
func TestGrow(t *testing.T) {
	f, im := setup(t)
	im.FS = "btrfs"
	noCOW = func(string) error { return nil }
	if _, err := Grow(f.run, im); err == nil {
		t.Fatal("missing image")
	}
	if _, err := Ensure(f.run, im); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	if a, err := Grow(f.run, im); err != nil || a != "kept" || len(f.calls) != 0 {
		t.Fatalf("same size: %s %v %v", a, err, f.calls)
	}
	im.SizeMB = 256
	if a, err := Grow(f.run, im); err != nil || a != "grown" {
		t.Fatalf("grow: %s %v", a, err)
	}
	if st, _ := os.Stat(im.File); st.Size() != 256<<20 {
		t.Fatalf("file %d", st.Size())
	}
	if j := strings.Join(f.calls, "\n"); !strings.Contains(j, "losetup -c /dev/loop9") || !strings.Contains(j, "btrfs filesystem resize max") || strings.Contains(j, "mount") {
		t.Fatalf("calls:\n%s", j)
	}
	im.SizeMB, im.Preallocate = 512, true
	f.calls = nil
	if _, err := Grow(f.run, im); err != nil || !strings.Contains(strings.Join(f.calls, "\n"), "fallocate -l 536870912") {
		t.Fatalf("preallocate: %v %v", err, f.calls)
	}
	im.SizeMB = 64
	if _, err := Grow(f.run, im); err == nil || !strings.Contains(err.Error(), "shrinking") {
		t.Fatalf("shrink: %v", err)
	}
	im.SizeMB = 1024
	_ = unmount(im.Mount)
	if _, err := Grow(f.run, im); err == nil || !strings.Contains(err.Error(), "not mounted") {
		t.Fatalf("unmounted: %v", err)
	}
	im.FS = "xfs"
	if _, err := Grow(f.run, im); err == nil {
		t.Fatal("unknown fs")
	}
}

// Regression (live, bbb-invoices 2026-11-20): "noatime" in the btrfs mount
// data made mount(2) fail with EINVAL; VFS flags go into the flags word.
func TestMountDataHasNoVFSFlags(t *testing.T) {
	vfs := []string{"noatime", "nodiratime", "relatime", "ro", "rw", "noexec", "nosuid", "nodev", "sync", "remount", "bind"}
	for _, n := range []string{"ext4", "btrfs"} {
		fs, _ := lookupFS(n)
		for _, o := range strings.Split(fs.MountData, ",") {
			for _, v := range vfs {
				if o == v {
					t.Errorf("%s: VFS flag %q in mount data", n, o)
				}
			}
		}
	}
}
