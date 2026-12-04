package agentrun

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestMergePath(t *testing.T) {
	got := mergePath(`C:\Windows;C:\Users\a\.local\bin\;;C:\npm`, `c:\windows\;D:\tools;C:\npm`, ";")
	want := `C:\Windows;C:\Users\a\.local\bin\;C:\npm;D:\tools`
	if got != want {
		t.Fatalf("mergePath = %q, want %q", got, want)
	}
}

// A command that is in none of the PATH's folders is found in a usual place,
// with the extension of a command on Windows (claude.exe).
func TestFindCommandUsual(t *testing.T) {
	dir := t.TempDir()
	file := "claude"
	if runtime.GOOS == "windows" {
		file = "claude.exe"
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + t.TempDir()}
	got, err := findCommand("Claude Code", "claude", "", env, []string{filepath.Join(dir, "claude")})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, file); got != want {
		t.Fatalf("findCommand = %q, want %q", got, want)
	}
}
