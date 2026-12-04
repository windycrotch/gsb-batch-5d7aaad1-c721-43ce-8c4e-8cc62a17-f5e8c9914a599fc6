package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const profile = `mode: atomic
example.com/m/core/a.go:1.1,2.2 8 1
example.com/m/core/a.go:3.1,4.2 2 0
example.com/m/core/a.go:1.1,2.2 8 0
example.com/m/host/b.go:1.1,2.2 3 0
example.com/m/host/b.go:3.1,4.2 7 1
`

func TestParseProfileDedupesBlocks(t *testing.T) {
	got, err := parseProfile(strings.NewReader(profile))
	if err != nil {
		t.Fatal(err)
	}
	// the core block listed twice counts once, covered if hit in any binary
	if c := got["example.com/m/core"]; c.stmts != 10 || c.covered != 8 {
		t.Fatalf("core %+v", c)
	}
	if c := got["example.com/m/host"]; c.stmts != 10 || c.covered != 7 {
		t.Fatalf("host %+v", c)
	}
	if _, err := parseProfile(strings.NewReader("x 1\n")); err == nil {
		t.Fatal("bad line must fail")
	}
}

func gateRun(t *testing.T, floors string, g gate) (bool, string) {
	t.Helper()
	d := t.TempDir()
	pf, ff := filepath.Join(d, "c.out"), filepath.Join(d, "floors")
	_ = os.WriteFile(pf, []byte(profile), 0o644)
	_ = os.WriteFile(ff, []byte(floors), 0o644)
	out, _ := os.CreateTemp(d, "out")
	ok, err := run(pf, ff, g, out)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out.Name())
	return ok, string(b)
}

func TestGate(t *testing.T) {
	g := gate{total: 75, pkg: 80, slack: 10}
	// host at 70% < 80: fails unless listed
	if ok, out := gateRun(t, "", g); ok || !strings.Contains(out, "FAIL example.com/m/host 70.0%") {
		t.Fatalf("unlisted low package must fail:\n%s", out)
	}
	if ok, out := gateRun(t, "# host-only code\nm/host 65 needs root\n", g); !ok || !strings.Contains(out, "floor 65%: needs root") {
		t.Fatalf("listed floor must pass:\n%s", out)
	}
	if ok, out := gateRun(t, "m/host 50 too low\n", g); ok || !strings.Contains(out, "STALE example.com/m/host") {
		t.Fatalf("floor far below coverage must fail as stale:\n%s", out)
	}
	if ok, out := gateRun(t, "m/host 65 x\nm/gone 50 removed\n", g); ok || !strings.Contains(out, `STALE floor "m/gone"`) {
		t.Fatalf("entry for a missing package must fail:\n%s", out)
	}
	// total 75%: floor 76 fails
	if ok, out := gateRun(t, "m/host 65 x\n", gate{total: 76, pkg: 80, slack: 10}); ok || !strings.Contains(out, "FAIL total 75.0%") {
		t.Fatalf("total below floor must fail:\n%s", out)
	}
	d := t.TempDir()
	_ = os.WriteFile(filepath.Join(d, "f"), []byte("m/host 65\n"), 0o644)
	if _, err := readFloors(filepath.Join(d, "f")); err == nil {
		t.Fatal("an entry without a reason must be rejected")
	}
	if c := (counts{}); c.pct() != 100 {
		t.Fatal("no statements = fully covered")
	}
}
