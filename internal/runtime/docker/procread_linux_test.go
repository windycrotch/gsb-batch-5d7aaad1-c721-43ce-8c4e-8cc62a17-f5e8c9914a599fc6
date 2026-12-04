//go:build linux

package docker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadInRoot(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("host secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "run", "gha-phases"), []byte("job_hook 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := readInRoot(root, "/run/gha-phases")
	if err != nil || string(b) != "job_hook 1\n" {
		t.Fatalf("%q %v", b, err)
	}
	// A job can replace the file with a symlink: it resolves inside the root.
	if err := os.Symlink(outside, filepath.Join(root, "run", "abs")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../../../../.."+outside, filepath.Join(root, "run", "rel")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/run/abs", "/run/rel", "/../../../../" + outside} {
		if b, err := readInRoot(root, p); err == nil || strings.Contains(string(b), "secret") {
			t.Fatalf("%s escaped the root: %q %v", p, b, err)
		}
	}
	if _, err := readInRoot(root, "/run"); err == nil {
		t.Fatal("a directory is not a file")
	}
	if _, err := readInRoot(filepath.Join(root, "nope"), "/x"); err == nil {
		t.Fatal("missing root accepted")
	}
}
