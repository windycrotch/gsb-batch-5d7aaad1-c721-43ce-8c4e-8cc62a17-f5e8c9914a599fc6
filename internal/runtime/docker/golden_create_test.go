package docker

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

// GHA-022 guard: the exact Docker create request (config + host config +
// name) for representative runner specs. A runtime refactor must not change
// a byte; regenerate only for an intended change: go test ./internal/runtime
// -run TestGoldenCreate -update
var update = flag.Bool("update", false, "rewrite golden files")

func goldenSpecs() map[string]runtime.RunnerSpec {
	minimal := runtime.RunnerSpec{Image: "img:1", Network: "gha-ci"}
	minimal.Name, minimal.Owner, minimal.Profile, minimal.ScaleSet = "gha-bbb-ci-1a2b3c4d", "default/bbb-ci", "default", "bbb-ci"
	minimal.CPUs, minimal.MemoryMB, minimal.PidsLimit = 4, 10240, 16384

	full := minimal
	full.Name, full.Owner, full.Profile, full.ScaleSet = "gha-acme-9f8e7d6c", "acme/acme-ci", "acme", "acme-ci"
	full.Slice, full.CPUShares, full.MemoryLowMB = "gha-runners-acme.slice", 12288, 4096
	full.IODev, full.IOReadBps, full.IOWriteBps, full.IOReadIOPS, full.IOWriteIOPS, full.IOWeight = "8:0", 400<<20, 200<<20, 5000, 2000, 1000
	full.DiskDocker, full.DiskWork = "/var/lib/gha-scaleset/disks/x/docker", "/var/lib/gha-scaleset/disks/x/work"
	full.Mounts = []runtime.VolumeMount{
		{Source: "/run/gha-scaleset/stage/acme-shared", Target: "/mnt/shared", Env: "RUNNER_SHARED_DIR"},
		{Source: "/srv/tools", Target: "/opt/tools", ReadOnly: true},
	}
	full.JobSlots = []runtime.JobSlot{{Kind: "repo", Slot: "/srv/repos/.slots/gha-acme-9f8e7d6c", Mount: "/mnt/repo"},
		{Kind: "workflow", Slot: "/srv/wf/.slots/gha-acme-9f8e7d6c", Mount: "/mnt/workflow"}}
	full.RegistryMirror = "http://10.213.0.1:5000"
	full.RegistryCache = runtime.CacheSpec{URL: "http://10.213.0.1:5500", Token: "tok", Registries: []string{"docker.io", "ghcr.io"}}
	full.Env = map[string]string{"ACTIONS_RUNNER_INPUT_JITCONFIG": "jit", "B": "2", "A": "1"}
	full.DNS = []string{"10.213.0.1"}
	return map[string]runtime.RunnerSpec{"minimal": minimal, "full": full}
}

func TestGoldenCreate(t *testing.T) {
	for name, spec := range goldenSpecs() {
		t.Run(name, func(t *testing.T) {
			e, d := newFakeEngine(t)
			var body []byte
			e.on("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
				body, _ = io.ReadAll(r.Body)
				writeJSON(w, http.StatusCreated, map[string]any{"Id": "cid"})
			})
			e.on("POST /containers/cid/start", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
			if _, err := d.Start(t.Context(), Variant{Backend: SysboxName, OCIRuntime: "sysbox-runc"}, spec); err != nil {
				t.Fatal(err)
			}
			var pretty bytes.Buffer
			if err := json.Indent(&pretty, body, "", "  "); err != nil {
				t.Fatal(err)
			}
			req := e.requests()
			got := append([]byte(req[0]+"\n"), pretty.Bytes()...)
			compareGolden(t, filepath.Join("testdata", "create-"+name+".golden"), got)
		})
	}
}

func compareGolden(t *testing.T, path string, got []byte) {
	t.Helper()
	if *update {
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (create it with -update)", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s changed; diff it against the golden (-update only for an intended change):\n%s", path, got)
	}
}
