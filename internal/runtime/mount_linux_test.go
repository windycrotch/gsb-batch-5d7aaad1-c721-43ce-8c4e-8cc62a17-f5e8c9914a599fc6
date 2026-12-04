//go:build linux

package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// These exercise the host mount helpers without privileges: everything up to
// the mount syscall runs for real, the syscall itself is refused (EPERM) and
// must surface as an error. Skipped as root, where they would really mount.
func skipIfRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("would perform real mounts as root")
	}
}

func TestRemountFlags(t *testing.T) {
	base := uintptr(unix.MS_BIND | unix.MS_REMOUNT)
	cases := []struct {
		f    Flags
		want uintptr
	}{
		{Flags{}, base},
		{Flags{ReadOnly: true}, base | unix.MS_RDONLY},
		{Flags{NoExec: true, NoSuid: true}, base | unix.MS_NOEXEC | unix.MS_NOSUID},
		{Flags{true, true, true, true}, base | unix.MS_RDONLY | unix.MS_NOEXEC | unix.MS_NOSUID | unix.MS_NODEV},
	}
	for _, c := range cases {
		if got := remountFlags(c.f); got != c.want {
			t.Errorf("remountFlags(%+v) = %#x, want %#x", c.f, got, c.want)
		}
	}
}

func TestMakeMountTarget(t *testing.T) {
	d := t.TempDir()
	dir := filepath.Join(d, "dir")
	for i := 0; i < 2; i++ { // existing dir is fine
		if err := makeMountTarget(dir, true); err != nil {
			t.Fatal(err)
		}
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() || st.Mode().Perm() != 0o700 {
		t.Fatalf("dir target: %v %v", st, err)
	}
	file := filepath.Join(d, "file")
	if err := makeMountTarget(file, false); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(file); err != nil || !st.Mode().IsRegular() || st.Size() != 0 {
		t.Fatalf("file target: %v %v", st, err)
	}
	if err := makeMountTarget(filepath.Join(d, "nope", "x"), true); err == nil {
		t.Fatal("dir under missing parent accepted")
	}
	if err := makeMountTarget(filepath.Join(d, "nope", "x"), false); err == nil {
		t.Fatal("file under missing parent accepted")
	}
}

func TestSameFile(t *testing.T) {
	d := t.TempDir()
	a, b := filepath.Join(d, "a"), filepath.Join(d, "b")
	_ = os.WriteFile(a, nil, 0o600)
	_ = os.WriteFile(b, nil, 0o600)
	if err := os.Symlink(a, filepath.Join(d, "l")); err != nil {
		t.Fatal(err)
	}
	if !sameFile(a, filepath.Join(d, "l")) || sameFile(a, b) || sameFile(a, filepath.Join(d, "missing")) {
		t.Fatal("sameFile")
	}
}

func TestIsMountPointAndUnescape(t *testing.T) {
	if !isMountPoint("/") {
		t.Fatal("/ is always a mount point")
	}
	if isMountPoint(t.TempDir() + "/not-a-mount") {
		t.Fatal("plain dir reported as mount")
	}
	if got := unescapeMount(`/a\040b\011c\012d\134e`); got != "/a b\tc\nd\\e" {
		t.Fatalf("unescape %q", got)
	}
}

func TestHostStagerUnprivileged(t *testing.T) {
	skipIfRoot(t)
	h := HostStager{Dir: filepath.Join(t.TempDir(), "stage")}
	if _, err := h.Stage("k", filepath.Join(t.TempDir(), "missing"), Flags{}); err == nil || !strings.Contains(err.Error(), "volume source") {
		t.Fatalf("missing source: %v", err)
	}
	src := t.TempDir()
	_, err := h.Stage("vol", src, Flags{ReadOnly: true})
	if err == nil || !strings.Contains(err.Error(), "bind "+src) {
		t.Fatalf("unprivileged bind: %v", err)
	}
	// the target was prepared under Dir with a name derived from key + src + flags
	es, _ := os.ReadDir(h.Dir)
	if len(es) != 1 || !strings.HasPrefix(es[0].Name(), "vol-") || !es[0].IsDir() {
		t.Fatalf("staging target: %v", es)
	}
	// different flags -> different target
	_, _ = h.Stage("vol", src, Flags{})
	if es, _ := os.ReadDir(h.Dir); len(es) != 2 {
		t.Fatalf("flags not part of the staging name: %v", es)
	}
	// a file source gets a file target
	f := filepath.Join(src, "sock")
	_ = os.WriteFile(f, nil, 0o600)
	_, _ = h.Stage("file", f, Flags{})
	es, _ = os.ReadDir(h.Dir)
	for _, e := range es {
		if strings.HasPrefix(e.Name(), "file-") && e.IsDir() {
			t.Fatal("file source got a directory target")
		}
	}
}

func TestHostStagerDirError(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "f")
	_ = os.WriteFile(blocker, nil, 0o600)
	if _, err := (HostStager{Dir: filepath.Join(blocker, "stage")}).Stage("k", t.TempDir(), Flags{}); err == nil {
		t.Fatal("stage dir under a file accepted")
	}
}

func TestHostMounterUnprivileged(t *testing.T) {
	skipIfRoot(t)
	var m HostMounter
	dir := t.TempDir()
	if err := m.EnsureShared(dir); err == nil || !strings.Contains(err.Error(), "bind "+dir) {
		t.Fatalf("EnsureShared: %v", err)
	}
	if err := m.AttachIDMapped(dir, dir, 0, true, true); err == nil || !strings.Contains(err.Error(), "open userns of pid 0") {
		t.Fatalf("AttachIDMapped bad pid: %v", err)
	}
	if err := m.AttachIDMapped(filepath.Join(dir, "missing"), dir, os.Getpid(), true, true); err == nil {
		t.Fatal("AttachIDMapped succeeded unprivileged")
	}
	if err := m.Detach(dir); err != nil {
		t.Fatalf("Detach of a non-mount must be a no-op: %v", err)
	}
}
