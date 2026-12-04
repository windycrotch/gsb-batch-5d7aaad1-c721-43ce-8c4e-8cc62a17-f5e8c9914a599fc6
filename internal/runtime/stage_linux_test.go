//go:build linux

package runtime

import (
	"os"
	"path/filepath"
	"testing"
)

// Unstage removes leftover staging targets of a key (unmounted ones
// unprivileged); other keys stay; absent is no error.
func TestUnstageRemovesTargets(t *testing.T) {
	d := t.TempDir()
	for _, n := range []string{"clone-data-r1-aaaa", "clone-data-r1-bbbb", "clone-data-r2-cccc"} {
		if err := os.Mkdir(filepath.Join(d, n), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	h := HostStager{Dir: d}
	if err := h.Unstage("clone-data-r1"); err != nil {
		t.Fatal(err)
	}
	left, _ := filepath.Glob(filepath.Join(d, "*"))
	if len(left) != 1 || filepath.Base(left[0]) != "clone-data-r2-cccc" {
		t.Fatalf("left %v", left)
	}
	if err := h.Unstage("nothing"); err != nil {
		t.Fatal(err)
	}
}
