package resources

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHostUnitNames(t *testing.T) {
	if HostUnit("0123456789abcdef") != "runbox-host-runner-0123456789ab" || LegacyHostUnit("0123456789abcdef") != "gha-host-runner-0123456789ab" {
		t.Fatal(HostUnit("0123456789abcdef"), LegacyHostUnit("0123456789abcdef"))
	}
}

// A host runner started by 0.2x: unit gha-host-runner-<id> under
// gha.slice/gha-runners.slice (rfc RBX-001).
func TestCgroupDirLegacyHostRunner(t *testing.T) {
	root := t.TempDir()
	r := &Reader{Root: root}
	id := "0123456789abcdef"
	unit := filepath.Join(root, "gha.slice", "gha-runners.slice", "gha-runners-p.slice", LegacyHostUnit(id)+".service")
	if err := os.MkdirAll(unit, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := r.CgroupDir(id); got != unit || !r.isHostRunner(id) {
		t.Fatalf("CgroupDir = %s", got)
	}
}
