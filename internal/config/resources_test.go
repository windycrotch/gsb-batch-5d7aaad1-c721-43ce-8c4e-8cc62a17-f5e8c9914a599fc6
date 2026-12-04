package config

import (
	"strings"
	"testing"
)

// rfc GHA-011: old per-runner keys are rejected with the replacement named,
// in YAML (root and aux), flags and env.
func TestRemovedRunnerKeys(t *testing.T) {
	for body, want := range map[string]string{
		"runner: {cpus: 2}\n":                     "runner.cpus was removed in 0.11.0, use runner.resources.max.cpus",
		"runner:\n  pidsLimit: 10\n":              "runner.pidsLimit was removed in 0.11.0, use runner.resources.max.pids",
		"runner: {ioWeight: 50}\n":                "use runner.resources.min.cpus",
		"aux:\n  x:\n    runner: {memoryMB: 1}\n": "aux.x.runner.memoryMB was removed in 0.11.0, use aux.x.runner.resources.max.memoryMB",
	} {
		_, err := resolveFile(t, base+body, nil, nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: want %q, got %v", body, want, err)
		}
	}
	for args, want := range map[string]string{
		"--runner.diskMB=2048":       "flag --runner.diskMB was removed in 0.11.0, use --runner.resources.max.diskMB",
		"--aux.g.runner.ioReadMBps=": "flag --aux.g.runner.ioReadMBps was removed in 0.11.0, use --aux.g.runner.resources.max.ioReadMBps",
	} {
		if err := checkRemovedArgs([]string{args}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", args, want, err)
		}
	}
	if err := checkRemovedArgs([]string{"--runner.resources.max.cpus=2", "--", "--runner.cpus=1"}); err != nil {
		t.Errorf("new flags (and args after --) must pass: %v", err)
	}
	for env, want := range map[string]string{
		"GHA_SCALESET_RUNNER_CPUS=2":             "use runner.resources.max.cpus (env GHA_SCALESET_RUNNER_RESOURCES_MAX_CPUS)",
		"GHA_SCALESET_AUX_G_RUNNER_MEMORYMB=100": "env GHA_SCALESET_AUX_G_RUNNER_RESOURCES_MAX_MEMORYMB",
		"RUNBOX_RUNNER_CPUS=2":                   "use runner.resources.max.cpus (env RUNBOX_RUNNER_RESOURCES_MAX_CPUS)",
	} {
		if _, err := AuxEnv([]string{env}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", env, want, err)
		}
	}
	if _, err := AuxEnv([]string{"GHA_SCALESET_RUNNER_RESOURCES_MAX_CPUS=2"}); err != nil {
		t.Errorf("new env must pass: %v", err)
	}
}

func TestResourcesValidation(t *testing.T) {
	bad := map[string]string{
		"runner: {resources: {min: {cpus: 8}, max: {cpus: 4}}}":                 "min.cpus=8 > max.cpus=4",
		"runner: {resources: {min: {memoryMB: 20000}, max: {memoryMB: 10240}}}": "min.memoryMB=20000 > max.memoryMB=10240",
		"runner: {resources: {min: {diskMB: 4096}}}":                            "min.diskMB=4096 needs max.diskMB",
		"runner: {resources: {min: {diskMB: 8192}, max: {diskMB: 4096}}}":       "min.diskMB=8192 needs max.diskMB",
		"runner: {resources: {max: {ioReadIOPS: -1}}}":                          "ioReadIOPS",
		"runner: {timeouts: {admission: -1m}}":                                  "runner.timeouts.admission: >= 0",
		"runner: {resources: {max: {memoryMB: 100}}}":                           "memoryMB >= 512",
	}
	for body, want := range bad {
		_, err := resolveFile(t, base+body+"\n", nil, nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", body, want, err)
		}
	}
	// min without max.cpus = burst is unlimited: fine
	r, err := resolveFile(t, base+"runner: {resources: {min: {cpus: 8, memoryMB: 4096}, max: {cpus: 0}}, priority: 3}\nhost: {reserve: {cpus: 2}}\n", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := r.Profiles[0].Config.Run
	if p.Resources.Min.CPUs != 8 || p.Priority != 3 || !p.Resources.Guaranteed() || r.Host.Reserve.CPUs != 2 {
		t.Fatalf("parsed %+v host %+v", p, r.Host)
	}
	if (Resources{}).Guaranteed() {
		t.Error("no min must not be a guarantee")
	}
}

// min is free per profile (may exceed the root's, up to its own max), max
// a ceiling, host.* root only.
func TestResourcesProfileBounds(t *testing.T) {
	ok := twoClients + "\nrunner: {resources: {min: {cpus: 1}, max: {cpus: 4, memoryMB: 8192}}}\n"
	ok = strings.Replace(ok, "runner: {resources: {max: {cpus: 4, memoryMB: 8192}}, maxLifetime: 6h}\n", "", 1)
	r, err := resolveFile(t, ok, nil, []string{"--aux.gloss.runner.resources.min.cpus=2", "--aux.gloss.runner.priority=9"})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range r.Profiles {
		if p.ID == "gloss" && (p.Config.Run.Resources.Min.CPUs != 2 || p.Config.Run.Priority != 9) {
			t.Errorf("gloss min/priority: %+v", p.Config.Run.Resources)
		}
	}
	// 0 = unlimited ceilings: under an unlimited root a profile may set any
	// limit; under a capped root it may not go unlimited or above
	if _, err := resolveFile(t, ok, nil, []string{"--aux.gloss.runner.resources.max.ioReadIOPS=100"}); err != nil {
		t.Errorf("limit under an unlimited root must be allowed: %v", err)
	}
	capped := strings.Replace(ok, "max: {cpus: 4, memoryMB: 8192}", "max: {cpus: 4, memoryMB: 8192, ioReadIOPS: 500}", 1)
	for flag, want := range map[string]string{
		"--aux.gloss.runner.resources.max.ioReadIOPS=900": "ioReadIOPS=900 exceeds the root",
		"--aux.gloss.runner.resources.max.ioReadIOPS=0":   "ioReadIOPS=0 (unlimited) exceeds the root",
		"--aux.gloss.runner.resources.max.cpus=0":         "max.cpus=0 (unlimited) exceeds the root",
	} {
		if _, err := resolveFile(t, capped, nil, []string{flag}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", flag, want, err)
		}
	}
	if _, err := resolveFile(t, ok, nil, []string{"--aux.gloss.host.reserve.cpus=1"}); err == nil || !strings.Contains(err.Error(), "host.reserve.cpus") {
		t.Errorf("host.* must be root only: %v", err)
	}
}
