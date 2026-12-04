package runtime

import (
	"github.com/bigbadbyte/runbox/internal/brand"
	"sort"
	"strings"
)

// RunnerEnv builds the runner env (every backend: what the runner image
// reads) in a fixed order: driver env (sorted by
// key), registry mirror, registry cache, volume env, job slot env.
func RunnerEnv(s RunnerSpec) []string {
	var env []string
	keys := make([]string, 0, len(s.Env))
	for k := range s.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+s.Env[k])
	}
	if s.RegistryMirror != "" {
		env = append(env, "DOCKERD_REGISTRY_MIRROR="+s.RegistryMirror)
	}
	env = append(env, RegistryCacheEnv(s.RegistryCache)...)
	for _, vm := range s.Mounts {
		if vm.Env != "" {
			env = append(env, vm.Env+"="+vm.Target)
		}
	}
	env = append(env, jobSlotEnv(s.JobSlots)...)
	if len(s.DNS) > 0 {
		// read by the entrypoint: "dns" in the runner's own daemon.json
		env = append(env, withLegacy("DNS", "GHA_RUNNER_DNS", strings.Join(s.DNS, ","))...)
	}
	return env
}

// Runner image contract (rfc RBX-001): the daemon sends every variable under
// its runbox name (RUNBOX_<X>) and the name runner images up to 0.23.0 read,
// because profiles may pin such an image (runner.image) through 1.x.
// PhasesFile is where the image records its startup phases; images up to
// 0.23.0 write LegacyPhasesFile.
const (
	PhasesFile       = "/run/runbox-phases"
	LegacyPhasesFile = "/run/gha-phases"
)

// withLegacy: RUNBOX_<name>=v and <legacy>=v.
func withLegacy(name, legacy, v string) []string {
	return []string{brand.EnvPrefix + name + "=" + v, legacy + "=" + v}
}

// RegistryCacheEnv returns the registry cache client env, or nil unless URL,
// token and registries are all set.
func RegistryCacheEnv(g CacheSpec) []string {
	if g.URL == "" || g.Token == "" || len(g.Registries) == 0 {
		return nil
	}
	regs := strings.Join(g.Registries, ",")
	pre := brand.EnvPrefix + "REGISTRY_CACHE_"
	return []string{pre + "URL=" + g.URL, pre + "TOKEN=" + g.Token, pre + "REGISTRIES=" + regs,
		// runner images up to 0.23.0, and those before 0.6.0
		"GHA_REGISTRY_CACHE_URL=" + g.URL, "GHA_REGISTRY_CACHE_TOKEN=" + g.Token, "GHA_REGISTRY_CACHE_REGISTRIES=" + regs,
		"GHA_GATEWAY_URL=" + g.URL, "GHA_GATEWAY_TOKEN=" + g.Token, "GHA_GATEWAY_REGISTRIES=" + regs}
}

// jobSlotEnv returns RUNNER_<KIND>_DIR per job slot plus RUNBOX_JOB_MOUNTS
// (and GHA_SCALESET_JOB_MOUNTS) listing all slot mounts (nil without slots).
func jobSlotEnv(slots []JobSlot) []string {
	var env, waitFor []string
	for _, js := range slots {
		env = append(env, "RUNNER_"+strings.ToUpper(js.Kind)+"_DIR="+js.Mount)
		waitFor = append(waitFor, js.Mount)
	}
	if len(waitFor) > 0 {
		// read by the job-started hook: mounts that must be attached before step 1
		env = append(env, withLegacy("JOB_MOUNTS", "GHA_SCALESET_JOB_MOUNTS", strings.Join(waitFor, ":"))...)
	}
	return env
}
