package config

import (
	"os"
	"strings"
	"testing"
)

// 0.6.0: gateway -> registryCache. Old names keep working for one release.
func TestDeprecatedGatewayAlias(t *testing.T) {
	Deprecations()
	r, err := resolveFile(t, gwBase+"gateway: {enabled: true, listen: 10.213.0.1:5501}\nrunner: {registries: [ghcr.io]}\n", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !r.RegistryCache.Enabled || r.RegistryCache.Listen != "10.213.0.1:5501" {
		t.Fatalf("alias not applied: %+v", r.RegistryCache)
	}
	if d := strings.Join(Deprecations(), "\n"); !strings.Contains(d, "gateway is deprecated, use registryCache (accepted until 0.7.0)") {
		t.Fatalf("no deprecation note: %q", d)
	}
	if _, err := resolveFile(t, gwBase+"gateway: {enabled: true}\nregistryCache: {enabled: true}\n", nil, nil); err == nil || !strings.Contains(err.Error(), "both") {
		t.Fatalf("both keys accepted: %v", err)
	}
	if _, err := resolveFile(t, gwBase+"registryCache: {enabled: true}\nrunner: {registries: [ghcr.io]}\n", nil, nil); err != nil {
		t.Fatal(err)
	}
	if d := Deprecations(); len(d) != 0 {
		t.Fatalf("new name produced notes: %v", d)
	}
}

func TestDeprecatedFlagsAndEnv(t *testing.T) {
	Deprecations()
	got := renameDeprecatedArgs([]string{"--gateway.dir", "/x", "-gateway.listen=1.2.3.4:1", "--aux.acme.gateway.dir=/y", "--registryCache.enabled=true", "--", "--gateway.dir"})
	want := []string{"--registryCache.dir", "/x", "-registryCache.listen=1.2.3.4:1", "--aux.acme.registryCache.dir=/y", "--registryCache.enabled=true", "--", "--gateway.dir"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("args:\n got %v\nwant %v", got, want)
	}
	env := map[string]string{"GHA_SCALESET_GATEWAY_DIR": "/old", "GHA_SCALESET_GATEWAY_LISTEN": "1.1.1.1:1", "GHA_SCALESET_REGISTRYCACHE_LISTEN": "2.2.2.2:2"}
	c := Default()
	if err := ApplyEnv(c, func(k string) (string, bool) { v, ok := env[k]; return v, ok }); err != nil {
		t.Fatal(err)
	}
	if c.RegistryCache.Dir != "/old" || c.RegistryCache.Listen != "2.2.2.2:2" {
		t.Fatalf("env alias: dir=%q listen=%q (new name must win)", c.RegistryCache.Dir, c.RegistryCache.Listen)
	}
	if n := len(Deprecations()); n == 0 {
		t.Fatal("no deprecation notes for old env/flags")
	}
}

// Docs must not describe removed/renamed things as current (0.6.0 rename).
func TestNoStaleNamesInSchemaAndExamples(t *testing.T) {
	stale := []string{"gha-scaleset gateway", "gha-gateway", "GHA_GATEWAY_", "/srv/gha/cache", "gateway.enabled",
		"gateway-storage.sh", "created + firewalled by deploy/setup-network.sh", "no gateway for"}
	check := func(name, s string) {
		for _, x := range stale {
			if strings.Contains(s, x) {
				t.Errorf("%s mentions %q", name, x)
			}
		}
	}
	check("schema", string(Schema()))
	ents, _ := os.ReadDir("../../examples")
	for _, e := range ents {
		b, _ := os.ReadFile("../../examples/" + e.Name())
		check("examples/"+e.Name(), string(b))

	}
}

// rfc GHA-026: runner.maxLifetime/idleTimeout/resources.maxWait moved under
// runner.timeouts; accepted with a warning in YAML (root and aux), flags
// and env; old + new together is an error.
func TestDeprecatedTimeoutKeys(t *testing.T) {
	Deprecations()
	body := gwBase + "runner: {maxLifetime: 2h, idleTimeout: 10m, resources: {maxWait: 5m}}\n" +
		"aux:\n  p:\n    url: https://github.com/x\n    name: p\n    runner: {maxLifetime: 1h}\n"
	r, err := resolveFile(t, body, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	root, aux := r.Profiles[0].Run.Timeouts, r.Profiles[1].Run.Timeouts
	if root.Lifetime.String() != "2h0m0s" || root.Idle.String() != "10m0s" || root.Admission.String() != "5m0s" || aux.Lifetime.String() != "1h0m0s" {
		t.Fatalf("not moved: root %+v aux %+v", root, aux)
	}
	d := strings.Join(Deprecations(), "\n")
	for _, want := range []string{"runner.maxLifetime is deprecated, use runner.timeouts.lifetime (accepted until 0.18.0)",
		"runner.idleTimeout is deprecated, use runner.timeouts.idle", "runner.resources.maxWait is deprecated, use runner.timeouts.admission",
		"aux.p.runner.maxLifetime is deprecated, use aux.p.runner.timeouts.lifetime"} {
		if !strings.Contains(d, want) {
			t.Errorf("missing note %q in:\n%s", want, d)
		}
	}
	if _, err := resolveFile(t, gwBase+"runner: {maxLifetime: 2h, timeouts: {lifetime: 3h}}\n", nil, nil); err == nil ||
		!strings.Contains(err.Error(), "both runner.maxLifetime and runner.timeouts.lifetime set") {
		t.Fatalf("old + new: %v", err)
	}
	got := strings.Join(renameDeprecatedArgs([]string{"--runner.maxLifetime", "1h", "-runner.idleTimeout=5m", "--aux.p.runner.resources.maxWait=1m"}), " ")
	if got != "--runner.timeouts.lifetime 1h -runner.timeouts.idle=5m --aux.p.runner.timeouts.admission=1m" {
		t.Fatalf("flags: %s", got)
	}
	env := map[string]string{"RUNBOX_RUNNER_MAXLIFETIME": "1h"}
	if v, ok := deprecatedEnv(func(k string) (string, bool) { v, ok := env[k]; return v, ok })("RUNBOX_RUNNER_TIMEOUTS_LIFETIME"); !ok || v != "1h" {
		t.Fatal("env not mapped")
	}
	ae := renameDeprecatedAuxEnv([]string{"RUNBOX_AUX_P_RUNNER_IDLETIMEOUT=3m", "OTHER=1"})
	if ae[0] != "RUNBOX_AUX_P_RUNNER_TIMEOUTS_IDLE=3m" || ae[1] != "OTHER=1" {
		t.Fatalf("aux env: %v", ae)
	}
}

func TestTimeoutValidation(t *testing.T) {
	for body, want := range map[string]string{
		"runner: {timeouts: {lifetime: 1m}}":          "lifetime >= 5m and idle >= 1m",
		"runner: {timeouts: {start: 30s}}":            "runner.timeouts.start: 0 (off) or between 1m and lifetime",
		"runner: {timeouts: {job: 7h, lifetime: 6h}}": "runner.timeouts.job: 0 (off) or between 1m and lifetime",
		"runner: {timeouts: {stop: 0s}}":              "runner.timeouts.stop: >= 1s",
		"runner: {timeouts: {start: 5m, job: 2h}}":    "",
	} {
		_, err := resolveFile(t, gwBase+body+"\n", nil, nil)
		if want == "" {
			if err != nil {
				t.Errorf("%s: %v", body, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", body, want, err)
		}
	}
}
