package hostpaths

import (
	"os"
	"path/filepath"
	"testing"
)

func fsWith(t *testing.T, dirs ...string) (string, FS) {
	t.Helper()
	root := t.TempDir()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return root, FS{Root: root}
}

func TestPickPrefersEnvThenNewThenOnlyOld(t *testing.T) {
	root, fs := fsWith(t)
	if got := fs.Pick("/x/from-systemd", "/var/lib/runbox", "/var/lib/gha-scaleset"); got != "/x/from-systemd" {
		t.Fatalf("env: %q", got)
	}
	if got := fs.Pick("", "/var/lib/runbox", "/var/lib/gha-scaleset"); got != "/var/lib/runbox" {
		t.Fatalf("fresh host: %q", got)
	}
	_ = os.MkdirAll(filepath.Join(root, "var/lib/gha-scaleset"), 0o700)
	if got := fs.Pick("", "/var/lib/runbox", "/var/lib/gha-scaleset"); got != "/var/lib/gha-scaleset" {
		t.Fatalf("upgraded host (only the old dir): %q", got)
	}
	_ = os.MkdirAll(filepath.Join(root, "var/lib/runbox"), 0o700)
	if got := fs.Pick("", "/var/lib/runbox", "/var/lib/gha-scaleset"); got != "/var/lib/runbox" {
		t.Fatalf("both: %q", got)
	}
}

func TestLegacyDefault(t *testing.T) {
	root, fs := fsWith(t, "var/lib/gha-host-runners")
	if got, used := fs.LegacyDefault("/var/lib/runbox-host-runners", "/var/lib/gha-host-runners"); got != "/var/lib/gha-host-runners" || !used {
		t.Fatalf("only old: %q %v", got, used)
	}
	_ = os.MkdirAll(filepath.Join(root, "var/lib/runbox-host-runners"), 0o700)
	if got, used := fs.LegacyDefault("/var/lib/runbox-host-runners", "/var/lib/gha-host-runners"); got != "/var/lib/runbox-host-runners" || used {
		t.Fatalf("new exists: %q %v", got, used)
	}
}

func TestFindDisk(t *testing.T) {
	root, fs := fsWith(t, "var/lib/runbox/disks", "var/lib/gha-scaleset/disks")
	_ = os.WriteFile(filepath.Join(root, "var/lib/gha-scaleset/disks/gha-ci-1.img"), nil, 0o600)
	dirs := []string{"/var/lib/runbox/disks", "/var/lib/gha-scaleset/disks"}
	if got := fs.FindDisk(dirs, "gha-ci-1"); got != "/var/lib/gha-scaleset/disks" {
		t.Fatalf("runner started by 0.2x: %q", got)
	}
	if got := fs.FindDisk(dirs, "rbx-ci-1"); got != "/var/lib/runbox/disks" {
		t.Fatalf("new runner: %q", got)
	}
}
