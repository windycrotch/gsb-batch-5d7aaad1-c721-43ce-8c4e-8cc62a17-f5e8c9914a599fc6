package main

import (
	"path/filepath"
	"testing"
)

func TestDefaultNodeDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	want := filepath.Join(home, ".imece", "default")
	if got, err := defaultNodeDir(); err != nil || got != want {
		t.Fatalf("got %q %v, want %q", got, err, want)
	}
}
