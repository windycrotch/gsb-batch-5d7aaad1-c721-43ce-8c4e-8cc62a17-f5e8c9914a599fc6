package config

import (
	"strings"
	"testing"
)

func lookupIn(env map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := env[k]; return v, ok }
}

func TestEnvNameUsesRunboxPrefix(t *testing.T) {
	if got := EnvName("app.clientID"); got != "RUNBOX_APP_CLIENTID" {
		t.Fatalf("EnvName = %q", got)
	}
}

func TestApplyEnvReadsLegacyPrefixWithWarning(t *testing.T) {
	Deprecations()
	c := &Config{}
	if err := ApplyEnv(c, lookupIn(map[string]string{"GHA_SCALESET_TOKEN": "old"})); err != nil {
		t.Fatal(err)
	}
	if c.Token != "old" {
		t.Fatalf("token = %q, want the GHA_SCALESET_TOKEN value", c.Token)
	}
	if n := strings.Join(Deprecations(), "\n"); !strings.Contains(n, "GHA_SCALESET_TOKEN") || !strings.Contains(n, "RUNBOX_TOKEN") {
		t.Fatalf("deprecation notes %q", n)
	}
}

func TestApplyEnvNewPrefixWins(t *testing.T) {
	Deprecations()
	c := &Config{}
	if err := ApplyEnv(c, lookupIn(map[string]string{"GHA_SCALESET_TOKEN": "old", "RUNBOX_TOKEN": "new"})); err != nil {
		t.Fatal(err)
	}
	if c.Token != "new" {
		t.Fatalf("token = %q, want new", c.Token)
	}
	if n := Deprecations(); len(n) != 0 {
		t.Fatalf("unexpected deprecation notes %q", n)
	}
}

func TestApplyEnvLegacyPrefixAndOldKey(t *testing.T) {
	// both renames at once: old prefix and a pre-0.18 key name
	Deprecations()
	c := &Config{}
	if err := ApplyEnv(c, lookupIn(map[string]string{"GHA_SCALESET_RUNNER_IDLETIMEOUT": "5m"})); err != nil {
		t.Fatal(err)
	}
	if c.Run.Timeouts.Idle.String() != "5m0s" {
		t.Fatalf("idle = %v", c.Run.Timeouts.Idle)
	}
}

func TestLegacyEnviron(t *testing.T) {
	Deprecations()
	got := legacyEnviron([]string{
		"GHA_SCALESET_AUX_GLOSS_APP_INSTALLATIONID=2",
		"GHA_SCALESET_VOLUMES_TOOLS_HOSTPATH=/old",
		"RUNBOX_VOLUMES_TOOLS_HOSTPATH=/new",
		"PATH=/bin",
	})
	want := []string{"RUNBOX_AUX_GLOSS_APP_INSTALLATIONID=2", "RUNBOX_VOLUMES_TOOLS_HOSTPATH=/new", "PATH=/bin"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	n := strings.Join(Deprecations(), "\n")
	if !strings.Contains(n, "GHA_SCALESET_AUX_GLOSS_APP_INSTALLATIONID") || !strings.Contains(n, "ignored") {
		t.Fatalf("deprecation notes %q", n)
	}
}

func TestAuxEnvAndRootVolumeEnvAcceptLegacyPrefix(t *testing.T) {
	aux, err := AuxEnv([]string{"GHA_SCALESET_AUX_GLOSS_APP_INSTALLATIONID=2"})
	if err != nil || len(aux) != 1 || aux[0].Profile != "gloss" || aux[0].Key != "app.installationID" {
		t.Fatalf("aux = %+v, %v", aux, err)
	}
	vols, err := RootVolumeEnv([]string{"GHA_SCALESET_VOLUMES_TOOLS_HOSTPATH=/srv/t"})
	if err != nil || len(vols) != 1 || vols[0].Key != "volumes.tools.hostPath" {
		t.Fatalf("volumes = %+v, %v", vols, err)
	}
}

func TestNamePrefixDefaultsAndLegacy(t *testing.T) {
	c := &Config{Name: "ci"}
	if got := c.defaultNamePrefix(DefaultProfile); got != "rbx-ci-" {
		t.Fatalf("default = %q", got)
	}
	c.Run.NamePrefix = "rbx-ci-"
	if got := c.LegacyNamePrefix(DefaultProfile); got != "gha-ci-" {
		t.Fatalf("legacy (root) = %q", got)
	}
	c.Run.NamePrefix = "rbx-gloss-"
	if got := c.LegacyNamePrefix("gloss"); got != "gha-gloss-" {
		t.Fatalf("legacy (aux) = %q", got)
	}
	c.Run.NamePrefix = "custom-"
	if got := c.LegacyNamePrefix(DefaultProfile); got != "" {
		t.Fatalf("an explicit prefix has no legacy one, got %q", got)
	}
}

func TestDefaultsOnAnUpgradedHostKeepTheOldPaths(t *testing.T) {
	defer func(p func(cur, legacy string) (string, bool)) { legacyPath = p }(legacyPath)
	legacyPath = func(cur, legacy string) (string, bool) { return cur, false }
	c := Default()
	if c.Run.Network != "runbox" || c.Run.Sandbox.Host.Dir != "/var/lib/runbox-host-runners" ||
		c.RegistryCache.Dir != "/srv/runbox/registry-cache" || c.DNS.Control != "/run/runbox-dns/control.sock" ||
		c.RegistryCache.Control != "/run/runbox-registry-cache/control.sock" {
		t.Fatalf("fresh host defaults: %+v / %q %q %q %q", c.Run.Network, c.Run.Sandbox.Host.Dir, c.RegistryCache.Dir, c.DNS.Control, c.RegistryCache.Control)
	}
	legacyPath = func(cur, legacy string) (string, bool) { return legacy, true }
	Deprecations()
	c = Default()
	if c.Run.Network != "gha-ci" || c.Run.Sandbox.Host.Dir != "/var/lib/gha-host-runners" ||
		c.RegistryCache.Dir != "/srv/gha/registry-cache" || c.DNS.Control != "/run/gha-dns/control.sock" ||
		c.RegistryCache.Control != "/run/gha-registry-cache/control.sock" {
		t.Fatalf("upgraded host defaults: %q %q %q %q %q", c.Run.Network, c.Run.Sandbox.Host.Dir, c.RegistryCache.Dir, c.DNS.Control, c.RegistryCache.Control)
	}
	if len(Deprecations()) != 0 {
		t.Fatal("legacy defaults are normal on an upgraded host: no warning per load")
	}
	// explicit values always win
	if err := LoadBytes(c, []byte("runner:\n  network: mine\n"), "t"); err != nil || c.Run.Network != "mine" {
		t.Fatalf("explicit: %q %v", c.Run.Network, err)
	}
}
