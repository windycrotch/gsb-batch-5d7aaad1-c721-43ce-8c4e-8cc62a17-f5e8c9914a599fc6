package runtime

import (
	"strings"
	"testing"
)

func TestRunnerEnv(t *testing.T) {
	s := RunnerSpec{Env: map[string]string{"B": "2", "A": "1"}, RegistryMirror: "http://m",
		RegistryCache: CacheSpec{URL: "http://c", Token: "t", Registries: []string{"docker.io", "ghcr.io"}},
		Mounts:        []VolumeMount{{Target: "/mnt/shared", Env: "RUNNER_SHARED_DIR"}, {Target: "/opt/x"}},
		JobSlots:      []JobSlot{{Kind: "repo", Mount: "/mnt/repo"}, {Kind: "workflow", Mount: "/mnt/wf"}},
		DNS:           []string{"10.0.0.1", "1.1.1.1"}}
	got := strings.Join(RunnerEnv(s), "\n")
	// runbox names, then the names runner images up to 0.23.0 read (rfc
	// RBX-001), then the pre-0.6.0 ones
	want := strings.Join([]string{"A=1", "B=2", "DOCKERD_REGISTRY_MIRROR=http://m",
		"RUNBOX_REGISTRY_CACHE_URL=http://c", "RUNBOX_REGISTRY_CACHE_TOKEN=t", "RUNBOX_REGISTRY_CACHE_REGISTRIES=docker.io,ghcr.io",
		"GHA_REGISTRY_CACHE_URL=http://c", "GHA_REGISTRY_CACHE_TOKEN=t", "GHA_REGISTRY_CACHE_REGISTRIES=docker.io,ghcr.io",
		"GHA_GATEWAY_URL=http://c", "GHA_GATEWAY_TOKEN=t", "GHA_GATEWAY_REGISTRIES=docker.io,ghcr.io",
		"RUNNER_SHARED_DIR=/mnt/shared", "RUNNER_REPO_DIR=/mnt/repo", "RUNNER_WORKFLOW_DIR=/mnt/wf",
		"RUNBOX_JOB_MOUNTS=/mnt/repo:/mnt/wf", "GHA_SCALESET_JOB_MOUNTS=/mnt/repo:/mnt/wf",
		"RUNBOX_DNS=10.0.0.1,1.1.1.1", "GHA_RUNNER_DNS=10.0.0.1,1.1.1.1"}, "\n")
	if got != want {
		t.Fatalf("env:\n%s\nwant:\n%s", got, want)
	}
	if len(RunnerEnv(RunnerSpec{})) != 0 || RegistryCacheEnv(CacheSpec{URL: "u", Token: "t"}) != nil {
		t.Fatal("empty spec / incomplete cache must give no env")
	}
	if OwnerKey("p", "s") != "p/s" || (Handle{Backend: "b", ID: "x"}).String() != "x" {
		t.Fatal("owner key / handle string")
	}
}

func TestPhasesFiles(t *testing.T) {
	if PhasesFile != "/run/runbox-phases" || LegacyPhasesFile != "/run/gha-phases" {
		t.Fatal(PhasesFile, LegacyPhasesFile)
	}
}
