//go:build linux

package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLookPath(t *testing.T) {
	d := t.TempDir()
	exe := filepath.Join(d, "tool")
	_ = os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755)
	_ = os.WriteFile(filepath.Join(d, "noexec"), nil, 0o644)
	if p, err := lookPath("tool", []string{"PATH=" + d}); err != nil || p != exe {
		t.Fatalf("%q %v", p, err)
	}
	if p, _ := lookPath("/abs/x", nil); p != "/abs/x" {
		t.Fatal("absolute")
	}
	if _, err := lookPath("noexec", []string{"PATH=" + d}); err == nil {
		t.Fatal("non-executable accepted")
	}
	if _, err := lookPath("missing", nil); err == nil {
		t.Fatal("missing accepted")
	}
}

func TestTouchAndEnterRejects(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a", "b")
	if err := touch(p); err != nil {
		t.Fatal(err)
	}
	if err := Enter(Spec{Root: "/"}); err == nil {
		t.Fatal("invalid spec entered")
	}
	if err := run(Step{Kind: Mkdir, Target: filepath.Join(t.TempDir(), "x/y")}); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "l")
	for i := 0; i < 2; i++ { // existing symlink is fine
		if err := run(Step{Kind: Symlink, Source: "/proc/self/fd", Target: link}); err != nil {
			t.Fatal(err)
		}
	}
	if os.Geteuid() != 0 {
		if err := run(Step{Kind: Mount, Source: "tmpfs", Target: t.TempDir(), FSType: "tmpfs"}); err == nil {
			t.Fatal("mount as non-root succeeded")
		}
	}
}
