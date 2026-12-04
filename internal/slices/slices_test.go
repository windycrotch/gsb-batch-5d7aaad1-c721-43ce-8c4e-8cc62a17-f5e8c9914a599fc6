package slices

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsure(t *testing.T) {
	Dir = t.TempDir()
	var calls []string
	x := func(a ...string) error { calls = append(calls, strings.Join(a, " ")); return nil }
	got, err := Ensure(x, Limits{CPUs: 12, MemoryMB: 49152}, map[string]Limits{"default": {}, "gloss-2": {CPUs: 1.5}})
	if err != nil {
		t.Fatal(err)
	}
	if got["default"] != "runbox-runners-default.slice" || got["gloss-2"] != "runbox-runners-gloss_2.slice" {
		t.Fatalf("names: %v", got)
	}
	root, _ := os.ReadFile(filepath.Join(Dir, Root))
	if !strings.Contains(string(root), "CPUQuota=1200%") || !strings.Contains(string(root), "MemoryMax=49152M") {
		t.Fatalf("root unit:\n%s", root)
	}
	g, _ := os.ReadFile(filepath.Join(Dir, "runbox-runners-gloss_2.slice"))
	if !strings.Contains(string(g), "CPUQuota=150%") || strings.Contains(string(g), "MemoryMax") {
		t.Fatalf("profile unit:\n%s", g)
	}
	d, _ := os.ReadFile(filepath.Join(Dir, "runbox-runners-default.slice"))
	if strings.Contains(string(d), "CPUQuota") {
		t.Fatalf("no limits must write no quota:\n%s", d)
	}
	if calls[0] != "daemon-reload" || len(calls) != 4 {
		t.Fatalf("calls: %v", calls)
	}
	if _, err := Ensure(x, Limits{}, map[string]Limits{"a-b": {}, "a_b": {}}); err == nil {
		t.Fatal("slice name collision accepted")
	}
}

// rfc GHA-011: memory.low only protects runners inside a protected parent.
func TestProtectionUnits(t *testing.T) {
	got := unit("x", Limits{MemoryLowMB: 49152, CPUWeight: 1500})
	for _, want := range []string{"MemoryLow=49152M\n", "CPUWeight=1500\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("root unit lacks %q:\n%s", want, got)
		}
	}
	if got := unit("p", Limits{MemoryLowMB: -1}); !strings.Contains(got, "MemoryLow=infinity\n") {
		t.Errorf("profile unit must pass protection down:\n%s", got)
	}
	if got := unit("none", Limits{}); strings.Contains(got, "MemoryLow") || strings.Contains(got, "CPUWeight") {
		t.Errorf("no protection must not be written:\n%s", got)
	}
}
