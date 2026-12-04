package diskimg

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// failOn returns an Exec that records calls like fakeX and fails the named command.
func failOn(f *fakeX, cmd string) Exec {
	return func(name string, args ...string) (string, error) {
		if name == cmd {
			f.calls = append(f.calls, name+" "+strings.Join(args, " "))
			return "", errors.New(cmd + " failed")
		}
		return f.run(name, args...)
	}
}

func skipIfRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission checks do not apply to root")
	}
}

func TestEnsureMkfsFailureRemovesImageAndDoesNotMount(t *testing.T) {
	f, im := setup(t)
	if _, err := Ensure(failOn(f, "mkfs.ext4"), im); err == nil || !strings.Contains(err.Error(), "mkfs.ext4 failed") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(im.File); !os.IsNotExist(err) {
		t.Fatalf("half-made image left behind: %v", err)
	}
	if mounted(im.Mount) {
		t.Fatal("mounted after mkfs failure")
	}
	// the next Ensure starts over and creates it
	if a, err := Ensure(f.run, im); err != nil || a != "created" {
		t.Fatalf("retry: %s %v", a, err)
	}
}

func TestEnsureFallocateFailureRemovesImage(t *testing.T) {
	f, im := setup(t)
	im.Preallocate = true
	if _, err := Ensure(failOn(f, "fallocate"), im); err == nil {
		t.Fatal("fallocate failure ignored")
	}
	if _, err := os.Stat(im.File); !os.IsNotExist(err) {
		t.Fatal("image left behind after fallocate failure")
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "mkfs") {
			t.Fatalf("mkfs ran after failed fallocate: %v", f.calls)
		}
	}
}

func TestEnsureMkfsArgs(t *testing.T) {
	f, im := setup(t)
	if _, err := Ensure(f.run, im); err != nil {
		t.Fatal(err)
	}
	want := "mkfs.ext4 -q -F -m 0 -E lazy_itable_init=1,lazy_journal_init=1 " + im.File
	if f.calls[0] != want {
		t.Fatalf("first call %q, want %q", f.calls[0], want)
	}
	st, err := os.Stat(filepath.Dir(im.File))
	if err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("image dir mode: %v %v", st.Mode(), err)
	}
	if st, err := os.Stat(im.File); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("image file mode: %v", err)
	}
}

func TestEnsureAlreadyMountedIsNotRemounted(t *testing.T) {
	f, im := setup(t)
	if _, err := Ensure(f.run, im); err != nil {
		t.Fatal(err)
	}
	mountLoop = func(string, string, FS, bool) error { t.Fatal("remounted a mounted image"); return nil }
	im.SizeMB = 96
	if a, err := Ensure(f.run, im); err != nil || a != "grown" {
		t.Fatalf("grow mounted: %s %v", a, err)
	}
	if st, _ := os.Stat(im.File); st.Size() != 96<<20 {
		t.Fatalf("size %d", st.Size())
	}
	if last := f.calls[len(f.calls)-1]; last != "resize2fs /dev/loop9" {
		t.Fatalf("last call %q", last)
	}
	if !strings.Contains(strings.Join(f.calls, "\n"), "losetup -c /dev/loop9") {
		t.Fatalf("capacity not refreshed before resize: %v", f.calls)
	}
}

func TestEnsureUnmountedExistingImageIsMounted(t *testing.T) {
	f, im := setup(t)
	if _, err := Ensure(f.run, im); err != nil {
		t.Fatal(err)
	}
	if err := unmount(im.Mount); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	if a, err := Ensure(f.run, im); err != nil || a != "kept" {
		t.Fatalf("%s %v", a, err)
	}
	if len(f.calls) != 1 || !strings.HasPrefix(f.calls[0], "mount -t ext4 -o loop,nodev,nosuid "+im.File) {
		t.Fatalf("calls %v", f.calls)
	}
}

func TestEnsureMountFailure(t *testing.T) {
	_, im := setup(t)
	mountLoop = func(string, string, FS, bool) error { return errors.New("no loop") }
	if _, err := Ensure(func(string, ...string) (string, error) { return "", nil }, im); err == nil || err.Error() != "no loop" {
		t.Fatalf("err = %v", err)
	}
}

func TestEnsureGrowFailures(t *testing.T) {
	cases := []struct {
		name string
		prep func(f *fakeX) Exec
		want string
	}{
		{"loop device lookup", func(f *fakeX) Exec {
			loopDevOf = func(string) (string, error) { return "", errors.New("no dev") }
			return f.run
		}, "no dev"},
		{"refresh capacity", func(f *fakeX) Exec {
			refreshCapacity = func(string) error { return errors.New("no capacity") }
			return f.run
		}, "no capacity"},
		{"resize2fs", func(f *fakeX) Exec { return failOn(f, "resize2fs") }, "resize2fs failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, im := setup(t)
			if _, err := Ensure(f.run, im); err != nil {
				t.Fatal(err)
			}
			var gotDir string
			loopDevOf = func(d string) (string, error) { gotDir = d; return "/dev/loop9", nil }
			x := c.prep(f)
			im.SizeMB = 80
			im.Mount += "/" // growFS must clean the mount path
			if _, err := Ensure(x, im); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if c.name != "loop device lookup" && gotDir != filepath.Clean(im.Mount) {
				t.Fatalf("loopDevOf(%q), want cleaned path", gotDir)
			}
		})
	}
}

func TestEnsureDirErrors(t *testing.T) {
	f, im := setup(t)
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	bad := im
	bad.File = filepath.Join(blocker, "x.img")
	if _, err := Ensure(f.run, bad); err == nil {
		t.Fatal("image dir under a regular file accepted")
	}
	bad = im
	bad.Mount = filepath.Join(blocker, "mnt")
	if _, err := Ensure(f.run, bad); err == nil {
		t.Fatal("mount dir under a regular file accepted")
	}
	if len(f.calls) != 0 {
		t.Fatalf("commands ran despite dir errors: %v", f.calls)
	}
}

func TestEnsureStatError(t *testing.T) {
	f, im := setup(t)
	if err := os.MkdirAll(filepath.Dir(im.File), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(im.File, im.File); err != nil { // ELOOP on stat
		t.Fatal(err)
	}
	if _, err := Ensure(f.run, im); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("calls %v", f.calls)
	}
}

func TestEnsureCreateOpenError(t *testing.T) {
	f, im := setup(t)
	if err := os.MkdirAll(filepath.Dir(im.File), 0o700); err != nil {
		t.Fatal(err)
	}
	// dangling symlink: stat says "missing", O_EXCL create refuses it
	if err := os.Symlink(filepath.Join(t.TempDir(), "nowhere"), im.File); err != nil {
		t.Fatal(err)
	}
	if _, err := Ensure(f.run, im); err == nil || !errors.Is(err, os.ErrExist) {
		t.Fatalf("err = %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("mkfs ran: %v", f.calls)
	}
}

// A size whose byte count overflows int64 (SizeMB<<20 < 0) makes the
// initial truncate fail; the error is returned before mkfs runs.
func TestEnsureCreateTruncateError(t *testing.T) {
	f, im := setup(t)
	im.SizeMB = 1 << 43
	if _, err := Ensure(f.run, im); err == nil {
		t.Fatal("impossible size accepted")
	}
	if len(f.calls) != 0 {
		t.Fatalf("calls %v", f.calls)
	}
}

func TestEnsureGrowTruncateError(t *testing.T) {
	skipIfRoot(t)
	f, im := setup(t)
	if _, err := Ensure(f.run, im); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(im.File, 0o400); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	im.SizeMB = 128
	if _, err := Ensure(f.run, im); err == nil {
		t.Fatal("truncate error ignored")
	}
	if len(f.calls) != 0 {
		t.Fatalf("resize ran after failed truncate: %v", f.calls)
	}
}

func TestRemoveErrors(t *testing.T) {
	f, im := setup(t)
	if _, err := Ensure(f.run, im); err != nil {
		t.Fatal(err)
	}
	unmount = func(string) error { return errors.New("busy") }
	if err := Remove(f.run, im); err == nil || err.Error() != "busy" {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(im.File); err != nil {
		t.Fatal("image deleted although still mounted")
	}

	_, im2 := setup(t)
	if err := os.MkdirAll(filepath.Join(im2.File, "child"), 0o700); err != nil { // non-empty dir: not removable
		t.Fatal(err)
	}
	if err := Remove(f.run, im2); err == nil {
		t.Fatal("remove error swallowed")
	}
}

func TestMountedUnreadableMountinfo(t *testing.T) {
	setup(t)
	mountsFile = filepath.Join(t.TempDir(), "missing")
	if mounted("/") {
		t.Fatal("unreadable mountinfo reported a mount")
	}
}

func TestMountedMatchesCleanPathOnly(t *testing.T) {
	setup(t)
	if err := os.WriteFile(mountsFile, []byte("36 35 98:0 / /mnt/a rw - ext4 /dev/loop1 rw\nshort line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]bool{"/mnt/a": true, "/mnt/a/": true, "/mnt/a/../a": true, "/mnt": false, "/mnt/ab": false} {
		if got := mounted(dir); got != want {
			t.Errorf("mounted(%q) = %v, want %v", dir, got, want)
		}
	}
}
