package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/scaler"
)

// GHA-022 guard: for every example config, the runner template each profile
// gets (what the daemon asks the runtime to start) and the scaler's
// admission inputs. A runtime refactor must not change it; regenerate only
// for an intended change: go test ./cmd/runbox -run TestGoldenRunnerSpecs -update
var updateGolden = flag.Bool("update", false, "rewrite golden files")

func TestGoldenRunnerSpecs(t *testing.T) {
	examples, _ := filepath.Glob("../../examples/*.yaml")
	if len(examples) == 0 {
		t.Fatal("no examples")
	}
	ioDeviceOf = func(string) (string, error) { return "8:0", nil }
	prev := volumeStager
	volumeStager = &runtime.FakeStager{} // records staging; staged paths become /stage/<key>
	t.Cleanup(func() { ioDeviceOf, volumeStager = ioDevice, prev })
	key := writeTestKey(t)
	var out bytes.Buffer
	for _, ex := range examples {
		res := resolveExample(t, ex, key)
		d := &daemon{res: res, log: discard(), slices: profileSlices(res)}
		d.ledger, _ = newLedger(res, discard())
		for _, p := range res.Profiles {
			spec, err := d.runnerSpec(p, discard())
			if err != nil {
				fmt.Fprintf(&out, "## %s [%s]\nerror: %v\n\n", filepath.Base(ex), p.ID, err)
				continue
			}
			b, _ := json.MarshalIndent(struct {
				Template any
				Need     scaler.Capacity
				Priority int
			}{spec, needOf(p.Config.Run.Resources), p.Config.Run.Priority}, "", "  ")
			fmt.Fprintf(&out, "## %s [%s]\n%s\n\n", filepath.Base(ex), p.ID, b)
		}
	}
	path := filepath.Join("testdata", "runner-specs.golden")
	if *updateGolden {
		_ = os.MkdirAll("testdata", 0o755)
		if err := os.WriteFile(path, out.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (create it with -update)", err)
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Errorf("runner specs changed; compare %s (-update only for an intended change):\n%s", path, firstDiff(want, out.Bytes()))
	}
}

// resolveExample loads an example with its key paths pointed at a test key.
func resolveExample(t *testing.T, path, key string) *config.Resolved {
	t.Helper()
	b, _ := os.ReadFile(path)
	s := string(b)
	for _, k := range []string{"/etc/runbox/app.pem", "/etc/runbox/gloss.pem", "/Users/ci/.config/runbox/app.pem"} {
		s = strings.ReplaceAll(s, k, key)
	}
	tok := filepath.Join(t.TempDir(), "registry.token") // rfc GHA-028
	_ = os.WriteFile(tok, []byte("tok\n"), 0o600)
	s = strings.ReplaceAll(s, "/etc/runbox/ghcr-read.token", tok)
	p := filepath.Join(t.TempDir(), filepath.Base(path))
	_ = os.WriteFile(p, []byte(s), 0o600)
	c := config.Default()
	if err := config.LoadFile(c, p); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if strings.Contains(path, "06-") { // token comes from env (as in the config example test)
		c.Token = "github_pat_test"
	}
	caps := config.CapabilitiesFor("linux")
	if strings.Contains(path, "-macos") {
		caps = config.CapabilitiesFor("darwin")
	}
	res, err := config.ResolveFor(caps, c, nil, nil)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	sort.Slice(res.Profiles, func(i, j int) bool { return res.Profiles[i].ID < res.Profiles[j].ID })
	return res
}

func firstDiff(want, got []byte) string {
	w, g := strings.Split(string(want), "\n"), strings.Split(string(got), "\n")
	for i := 0; i < len(w) && i < len(g); i++ {
		if w[i] != g[i] {
			return fmt.Sprintf("line %d:\n  want: %s\n  got:  %s", i+1, w[i], g[i])
		}
	}
	return fmt.Sprintf("length differs: want %d lines, got %d", len(w), len(g))
}
