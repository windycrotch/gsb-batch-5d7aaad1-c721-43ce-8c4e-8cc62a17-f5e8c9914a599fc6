package brand

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// oldNames are the 0.2x (gha-scaleset) identifiers renamed in rfc RBX-001.
var oldNames = regexp.MustCompile(`gha-scaleset|gha_scaleset|GHA_SCALESET_|io\.bbb\.gha-scaleset|\bgha-ci\b|GHA-CI|gha-runners|gha-host-runner|/srv/gha/|gha-dns|gha-registry-cache|/_gha/|gha-phases|GHA_RUNNER_(DNS|CONFINED)|GHA_REGISTRY_CACHE|gha-entrypoint|gha-registries|gha-job-started`)

// compat lists the non-test Go files that may name a 0.2x identifier, and
// why: each one reads or writes the old name next to the new one so 0.2x
// hosts, images and configs keep working through 1.x. Remove an entry
// (and the old name) in 2.0.0.
var compat = map[string]string{
	"internal/brand/brand.go":           "the Legacy* constants",
	"internal/config/legacyenv.go":      "GHA_SCALESET_* env read as RUNBOX_*",
	"internal/config/legacydefaults.go": "0.2x defaults kept on upgraded hosts",
	"internal/config/options.go":        "help: the legacy env prefix",
	"internal/config/profiles_args.go":  "doc: the legacy env prefix",
	"internal/config/removed.go":        "removed keys under both prefixes",
	"internal/config/config.go":         "doc of metrics.legacyNames",
	"internal/config/options_runner.go": "help: the 0.2x subuid line",
	"internal/config/schema.go":         "description: formerly gha-scaleset",
	"internal/metrics/legacy.go":        "gha_scaleset_* dual export",
	"internal/metrics/hist.go":          "doc of LegacyNames",
	"internal/netfw/netfw.go":           "GHA-CI chains removed on apply",
	"internal/runtime/env.go":           "runner env for 0.2x images",
	"internal/runtime/docker/docker.go": "GHA_RUNNER_CONFINED for 0.2x images",
	"internal/runtime/docker/labels.go": "doc: 0.2x labels written and read",
	"internal/runtime/host/host.go":     "GHA_RUNNER_CONFINED for 0.2x images",
	"internal/runtime/host/userns.go":   "0.2x subuid owner accepted",
	"internal/resources/resources.go":   "cgroups of 0.2x host runners",
	"internal/regcache/control.go":      "/_gha/creds for 0.2x images",
	"cmd/docker-credential-gha/main.go": "0.2x registry cache (path, env)",
	"cmd/runbox/main.go":                "0.2x state/runtime dirs; doc",
	"cmd/runbox/rootphase.go":           "runner disks in the 0.2x state dir",
	"cmd/runbox/cli.go":                 "help: formerly gha-scaleset, old env",
}

// Every non-test Go file naming a 0.2x identifier is a reviewed
// compatibility point (compat): new code uses internal/brand and the new
// names only.
func TestNoOldNamesOutsideCompat(t *testing.T) {
	root := filepath.Join("..", "..")
	var bad []string
	seen := map[string]bool{}
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			if !oldNames.Match(b) {
				return nil
			}
			seen[rel] = true
			if compat[rel] == "" {
				bad = append(bad, rel+": "+oldNames.FindString(string(b)))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	sort.Strings(bad)
	for _, b := range bad {
		t.Errorf("0.2x name in %s (use internal/brand, or add the file to compat with the reason)", b)
	}
	for f, why := range compat {
		if why != "" && !seen[f] {
			t.Errorf("compat entry %s no longer names an old identifier: remove it", f)
		}
	}
}
