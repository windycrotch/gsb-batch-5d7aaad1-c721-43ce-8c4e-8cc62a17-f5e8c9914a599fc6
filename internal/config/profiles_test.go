package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func resolveFile(t *testing.T, body string, env []string, args []string) (*Resolved, error) {
	t.Helper()
	c := Default()
	if err := LoadFile(c, write(t, body)); err != nil {
		return nil, err
	}
	ae, err := AuxEnv(env)
	if err != nil {
		return nil, err
	}
	rest, af, err := ExtractAuxArgs(args)
	if err != nil {
		return nil, err
	}
	_, vf, err := RootVolumeArgs(rest)
	if err != nil {
		return nil, err
	}
	ve, err := RootVolumeEnv(env)
	if err != nil {
		return nil, err
	}
	if err := ApplyRootVolumes(c, ve, vf); err != nil {
		return nil, err
	}
	return Resolve(c, ae, af)
}

func profile(t *testing.T, r *Resolved, name string) *Config {
	t.Helper()
	for _, p := range r.Profiles {
		if p.ID == name {
			return p.Config
		}
	}
	t.Fatalf("profile %q not active (have %v)", name, r.Names())
	return nil
}

const twoClients = `
url: https://github.com/bigbadbyte
maxRunners: 6
minRunners: 0
app: {clientID: Iv1.root, installationID: 1, privateKeyFile: KEY}
runner: {resources: {max: {cpus: 4, memoryMB: 8192}}, maxLifetime: 6h}
volumes: {shared: {hostPath: /srv/gha-shared}, repo: {hostPath: /srv/gha-repo}}
aux:
  gloss:
    url: https://github.com/gloss-org
    name: gloss-ci
    maxRunners: 2
    minRunners: 1
    app: {installationID: 2}
    runner: {resources: {max: {cpus: 2}}}
    volumes: {shared: {hostPath: /srv/gha-shared-gloss}}
`

func TestProfileInheritsAndOverrides(t *testing.T) {
	r, err := resolveFile(t, twoClients, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.Names(), ","); got != "default,gloss" {
		t.Fatalf("profiles %s", got)
	}
	g := profile(t, r, "gloss")
	d := profile(t, r, "default")
	if g.App.ClientID != "Iv1.root" || g.App.InstallationID != 2 || g.App.PrivateKey == "" {
		t.Fatalf("app not inherited/overridden: %+v", g.App)
	}
	if g.Run.Resources.Max.CPUs != 2 || g.Run.Resources.Max.MemoryMB != 8192 || g.Run.Timeouts.Lifetime.String() != "6h0m0s" {
		t.Fatalf("runner not inherited/overridden: %+v", g.Run)
	}
	if g.Volumes.Repo().HostPath != "/srv/gha-repo" || g.Volumes.Shared().HostPath != "/srv/gha-shared-gloss" || g.Volumes.Repo().MountPath != "/mnt/repo" {
		t.Fatalf("volumes not inherited/overridden: %+v", g.Volumes)
	}
	if g.Run.NamePrefix != "rbx-gloss-" || d.Run.NamePrefix != "rbx-bbb-ci-" {
		t.Fatalf("name prefixes default=%q gloss=%q", d.Run.NamePrefix, g.Run.NamePrefix)
	}
	if d.MaxRunners != 6 || g.MaxRunners != 2 || r.GlobalMax != 6 {
		t.Fatalf("max: default=%d gloss=%d global=%d", d.MaxRunners, g.MaxRunners, r.GlobalMax)
	}
	// labels inherited (root default) unless overridden
	if strings.Join(g.Labels, ",") != "self-hosted,linux,x64" {
		t.Fatalf("labels %v", g.Labels)
	}
}

func TestRootWithoutURLIsTemplateOnly(t *testing.T) {
	body := `
maxRunners: 4
app: {clientID: Iv1.shared, privateKeyFile: KEY}
aux:
  acme: {url: https://github.com/acme, app: {installationID: 11}}
  gloss: {url: https://github.com/gloss, app: {installationID: 12}, name: gloss-ci}
`
	r, err := resolveFile(t, body, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.Names(), ","); got != "acme,gloss" {
		t.Fatalf("root must be inactive without url; got %s", got)
	}
}

func TestEnvAndFlagsOverrideAuxFile(t *testing.T) {
	env := []string{"GHA_SCALESET_AUX_GLOSS_RUNNER_RESOURCES_MAX_CPUS=1.5", "GHA_SCALESET_AUX_GLOSS_MAXRUNNERS=1", "UNRELATED=1"}
	args := []string{"--aux.gloss.runner.resources.max.cpus", "1", "--aux.gloss.labels=gloss,self-hosted"}
	r, err := resolveFile(t, twoClients, env, args)
	if err != nil {
		t.Fatal(err)
	}
	g := profile(t, r, "gloss")
	if g.Run.Resources.Max.CPUs != 1 || g.MaxRunners != 1 || strings.Join(g.Labels, ",") != "gloss,self-hosted" {
		t.Fatalf("precedence: cpus=%v max=%d labels=%v", g.Run.Resources.Max.CPUs, g.MaxRunners, g.Labels)
	}
}

func TestAuxProfileOnlyFromFlags(t *testing.T) {
	k := writeKey(t)
	args := []string{"--aux.acme.url", "https://github.com/acme", "--aux.acme.app.installationID", "5"}
	body := "url: https://github.com/bigbadbyte\napp: {clientID: Iv1, installationID: 1, privateKeyFile: " + k + "}\n"
	r, err := resolveFile(t, body, nil, args)
	if err != nil {
		t.Fatal(err)
	}
	if profile(t, r, "acme").App.InstallationID != 5 {
		t.Fatal("flag-defined profile not applied")
	}
}

func TestDashedProfileNamesFromEnv(t *testing.T) {
	env := []string{"GHA_SCALESET_AUX_ACME_CORP_URL=https://github.com/acme-corp", "GHA_SCALESET_AUX_ACME_CORP_APP_INSTALLATIONID=9",
		"GHA_SCALESET_AUX_ACME_CORP_VOLUMES_SHARED_HOSTPATH="} // inherited root cache would be shared across owners
	r, err := resolveFile(t, twoClients, env, nil)
	if err != nil {
		t.Fatal(err)
	}
	if profile(t, r, "acme-corp").App.InstallationID != 9 {
		t.Fatal("env profile with dash not parsed")
	}
}

func TestCeilingsAndFloors(t *testing.T) {
	cases := map[string]string{
		"--aux.gloss.maxRunners=7":                        "aux.gloss.maxRunners=7 exceeds the root maxRunners=6",
		"--aux.gloss.runner.resources.max.cpus=8":         "aux.gloss.runner.resources.max.cpus=8 exceeds the root runner.resources.max.cpus=4",
		"--aux.gloss.runner.resources.max.memoryMB=16384": "aux.gloss.runner.resources.max.memoryMB=16384 exceeds",
		"--aux.gloss.runner.resources.max.pids=99999":     "aux.gloss.runner.resources.max.pids=99999 exceeds",
		"--aux.gloss.runner.timeouts.lifetime=12h":        "aux.gloss.runner.timeouts.lifetime=12h0m0s exceeds",
		"--aux.gloss.runner.timeouts.idle=2h":             "aux.gloss.runner.timeouts.idle=2h0m0s exceeds",
	}
	for flag, want := range cases {
		_, err := resolveFile(t, twoClients, nil, []string{flag})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want error containing %q, got %v", flag, want, err)
		}
	}
	// floor: root minRunners 1, profile 0 -> error
	body := strings.Replace(twoClients, "minRunners: 0\n", "minRunners: 1\n", 1)
	body = strings.Replace(body, "    minRunners: 1\n", "    minRunners: 0\n", 1)
	if _, err := resolveFile(t, body, nil, nil); err == nil || !strings.Contains(err.Error(), "below the root minRunners=1") {
		t.Errorf("floor not enforced: %v", err)
	}
	// lowering ceilings / raising floors is fine (twoClients itself)
	if _, err := resolveFile(t, twoClients, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestSumOfMinRunnersMustFitRootMax(t *testing.T) {
	body := strings.Replace(twoClients, "maxRunners: 6", "maxRunners: 2\nminRunners: 1", 1)
	body = strings.Replace(body, "minRunners: 0\n", "", 1)
	body = strings.Replace(body, "    maxRunners: 2\n    minRunners: 1\n", "    maxRunners: 2\n    minRunners: 2\n", 1)
	_, err := resolveFile(t, body, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "total 3) exceed the root maxRunners=2") {
		t.Fatalf("want sum-of-min error, got %v", err)
	}
}

func TestGlobalKeysRejectedInProfiles(t *testing.T) {
	for _, bad := range []string{"logLevel: debug", "logFormat: json", "runner: {allowedRuntimes: [runc]}", "runner: {network: bridge}", "aux: {x: {}}"} {
		_, err := resolveFile(t, twoClients+"    "+bad+"\n", nil, nil)
		if err == nil || !strings.Contains(err.Error(), "global") {
			t.Errorf("%q: want 'global' error, got %v", bad, err)
		}
	}
	for _, flag := range []string{"--aux.gloss.logLevel", "--aux.gloss.runner.allowedRuntimes", "--aux.gloss.runner.network"} {
		if _, _, err := ExtractAuxArgs([]string{flag, "x"}); err == nil || !strings.Contains(err.Error(), "global") {
			t.Errorf("%s: want 'global' error, got %v", flag, err)
		}
	}
	if _, err := AuxEnv([]string{"GHA_SCALESET_AUX_GLOSS_RUNNER_ALLOWEDRUNTIMES=runc"}); err == nil {
		t.Error("env allowedRuntimes override accepted")
	}
}

func TestCrossProfileSafety(t *testing.T) {
	// same scale set registered twice (gloss drops url+name -> inherits root's)
	dup := strings.Replace(twoClients, "    url: https://github.com/gloss-org\n    name: gloss-ci\n", "", 1)
	dup = strings.Replace(dup, "/srv/gha-shared-gloss", "/srv/gha-shared", 1) // same owner now: sharing is allowed
	if !strings.Contains(dup, "gloss:\n    maxRunners") {
		t.Fatalf("test fixture edit failed:\n%s", dup)
	}
	if _, err := resolveFile(t, dup, nil, nil); err == nil || !strings.Contains(err.Error(), "same scale set") {
		t.Errorf("duplicate scale set not rejected: %v", err)
	}
	// shared volume across owners
	shared := strings.Replace(twoClients, "/srv/gha-shared-gloss", "/srv/gha-shared", 1)
	if _, err := resolveFile(t, shared, nil, nil); err == nil || !strings.Contains(err.Error(), "must never span GitHub owners") {
		t.Errorf("cross-owner cache not rejected: %v", err)
	}
	// inherited (not overridden) shared volume across owners is also caught
	inherited := strings.Replace(twoClients, "    volumes: {shared: {hostPath: /srv/gha-shared-gloss}}\n", "", 1)
	if _, err := resolveFile(t, inherited, nil, nil); err == nil || !strings.Contains(err.Error(), "never span GitHub owners") {
		t.Errorf("inherited cross-owner cache not rejected: %v", err)
	}
	// same owner, different repos may share
	same := strings.Replace(twoClients, "https://github.com/gloss-org", "https://github.com/bigbadbyte/other-repo", 1)
	same = strings.Replace(same, "/srv/gha-shared-gloss", "/srv/gha-shared", 1)
	if _, err := resolveFile(t, same, nil, nil); err != nil {
		t.Errorf("same-owner shared cache should be allowed: %v", err)
	}
}

func TestBadProfileNames(t *testing.T) {
	for _, n := range []string{"Default", "default", "root", "1abc", "a_b", strings.Repeat("a", 40)} {
		if _, err := resolveFile(t, twoClients+"  "+n+": {url: https://github.com/x}\n", nil, nil); err == nil {
			t.Errorf("profile name %q accepted", n)
		}
	}
}

// rfc GHA-017: the root runner config is "root" in metrics, aux profiles by name.
func TestMetricsName(t *testing.T) {
	if n := (Profile{ID: DefaultProfile}).MetricsName(); n != "root" {
		t.Errorf("root profile metrics name %q", n)
	}
	if n := (Profile{ID: "gloss"}).MetricsName(); n != "gloss" {
		t.Errorf("aux profile metrics name %q", n)
	}
}

func TestErrorsArePrefixedWithProfile(t *testing.T) {
	_, err := resolveFile(t, twoClients, nil, []string{"--aux.gloss.volumes.shared.hostPath", "relative"})
	if err == nil || !strings.Contains(err.Error(), "aux.gloss: volumes.shared") {
		t.Fatalf("want aux.gloss-prefixed error, got %v", err)
	}
}

func TestHelpListsEveryOptionOnce(t *testing.T) {
	h := ProfileRulesHelp()
	for _, o := range options {
		if c := strings.Count(h, " "+o.key+",") + strings.Count(h, " "+o.key+"\n"); c != 1 {
			t.Errorf("help mentions %s %d times in the rule lists", o.key, c)
		}
	}
}

func TestDumpShowsProfiles(t *testing.T) {
	r, err := resolveFile(t, twoClients, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	d := Dump(r)
	for _, want := range []string{"global.maxRunners=6", "[default]", "[gloss]", "app.installationID=2"} {
		if !strings.Contains(d, want) {
			t.Errorf("dump missing %q:\n%s", want, d)
		}
	}
	_ = os.Remove(filepath.Join(t.TempDir(), "x"))
}

func TestRepoVolumeBaseMayBeSharedAcrossOwners(t *testing.T) {
	// repo dirs are <base>/<owner>/<repo>: different owners never meet.
	r, err := resolveFile(t, twoClients, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if profile(t, r, "gloss").Volumes.Repo().HostPath != profile(t, r, "default").Volumes.Repo().HostPath {
		t.Fatal("fixture: expected same repo base")
	}
}

func TestOverlappingNamePrefixesRejected(t *testing.T) {
	_, err := resolveFile(t, twoClients, nil, []string{"--aux.gloss.runner.namePrefix", "rbx-bbb-ci-x"})
	if err == nil || !strings.Contains(err.Error(), "overlapping runner.namePrefix") {
		t.Fatalf("want prefix overlap error, got %v", err)
	}
}

func TestNullClearsInheritedValues(t *testing.T) {
	body := `url: https://github.com/bigbadbyte
app: {clientID: Iv1.root, installationID: 1, privateKeyFile: KEY}
labels: [self-hosted, linux, x64]
volumes:
  repo: {hostPath: /srv/gha/repos}
  tools: {hostPath: /opt/t, mountPath: /opt/t}
aux:
  acme:
    url: https://github.com/acme-corp
    name: acme-ci
    app: ~                      # no App: use a token instead
    token: github_pat_acme
    labels: ~                   # only the name
    volumes:
      tools: ~                  # drop an inherited extra volume
      repo: {mode: ~}           # back to the default mode
`
	r, err := resolveFile(t, body, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	a := profile(t, r, "acme")
	if a.App != (AppConfig{}) || a.Token != "github_pat_acme" {
		t.Fatalf("app not cleared: %+v token=%q", a.App, a.Token)
	}
	if strings.Join(a.AllLabels(), ",") != "acme-ci" {
		t.Fatalf("labels not cleared: %v", a.AllLabels())
	}
	if _, ok := a.Volumes["tools"]; ok || a.Volumes.Repo().HostPath != "/srv/gha/repos" || a.Volumes.Repo().Mode != "rwx" {
		t.Fatalf("volumes: %+v", a.Volumes)
	}
	d := profile(t, r, "default")
	if d.App.ClientID != "Iv1.root" || len(d.Volumes.Extra()) != 1 {
		t.Fatal("root changed by profile null")
	}
	// app: ~ without a token is an error (no credentials), not a silent fallback
	noTok := strings.Replace(body, "    token: github_pat_acme\n", "", 1)
	if _, err := resolveFile(t, noTok, nil, nil); err == nil || !strings.Contains(err.Error(), "aux.acme: credentials") {
		t.Fatalf("want missing-credentials error, got %v", err)
	}
	// globals can't be nulled from a profile either
	if _, err := resolveFile(t, body+"    logLevel: ~\n", nil, nil); err == nil || !strings.Contains(err.Error(), "global") {
		t.Fatalf("want global error, got %v", err)
	}
}

func TestAppAndTokenConflict(t *testing.T) {
	body := `url: https://github.com/bigbadbyte
app: {clientID: Iv1.root, installationID: 1, privateKeyFile: KEY}
aux:
  acme:
    url: https://github.com/acme-corp
    token: github_pat_acme      # forgot app: ~
`
	if _, err := resolveFile(t, body, nil, nil); err == nil || !strings.Contains(err.Error(), "both app and token") {
		t.Fatalf("want conflict, got %v", err)
	}
}

func TestSchemaNullOnlyInProfiles(t *testing.T) {
	s := compileSchema(t)
	ok := map[string]any{"aux": map[string]any{"acme": map[string]any{
		"app": nil, "labels": nil, "token": "t",
		"runner":  map[string]any{"resources": map[string]any{"max": map[string]any{"cpus": nil}}},
		"volumes": map[string]any{"tools": nil, "repo": map[string]any{"mode": nil}},
	}}}
	if err := s.Validate(ok); err != nil {
		t.Fatalf("profile nulls should validate: %v", err)
	}
	for _, bad := range []map[string]any{
		{"app": nil},
		{"labels": nil},
		{"volumes": map[string]any{"repo": nil}},
		{"aux": map[string]any{"acme": map[string]any{"app": map[string]any{"bogus": nil}}}},
	} {
		if err := s.Validate(bad); err == nil {
			t.Errorf("should be rejected: %v", bad)
		}
	}
}

// rfc GHA-009 keys: ceilings per profile, root-only, validation.
func TestGHA009Keys(t *testing.T) {
	base := twoClients + "\nlimits: {cpus: 12, memoryMB: 49152}\n"
	base = strings.Replace(base, "runner: {resources: {max: {cpus: 4,", "runner: {resources: {max: {diskMB: 40960, ioWriteMBps: 200, cpus: 4,", 1)
	aux := map[string]string{
		"--aux.gloss.runner.resources.max.diskMB=81920":    "aux.gloss.runner.resources.max.diskMB=81920 exceeds",
		"--aux.gloss.runner.resources.max.ioWriteMBps=500": "aux.gloss.runner.resources.max.ioWriteMBps=500 exceeds",
		"--aux.gloss.limits.cpus=16":                       "aux.gloss.limits.cpus=16 exceeds",
		"--aux.gloss.limits.memoryMB=99999":                "aux.gloss.limits.memoryMB=99999 exceeds",
		"--aux.gloss.user=x":                               "user",
		"--aux.gloss.network.allow=10.1.1.1":               "network.allow",
	}
	for flag, want := range aux {
		_, err := resolveFile(t, base, nil, []string{flag})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want error containing %q, got %v", flag, want, err)
		}
	}
	rootBad := map[string]string{
		"runner: {diskMB: 100}":                  "runner.resources.max.diskMB: 0 (no cap) or >= 1024",
		"limits: {cpus: 1}":                      "runner.resources.max.cpus=4 exceeds limits.cpus=1",
		"user: root":                             "user: root is the default",
		"network: {allow: [0.0.0.0/0]}":          "defeats the firewall",
		"network: {allow: ['db.internal:5432']}": "hostnames are not accepted",
	}
	for extra, want := range rootBad {
		body := twoClients + "\n" + extra + "\n"
		if strings.HasPrefix(extra, "runner:") {
			kv := strings.TrimSuffix(strings.TrimPrefix(extra, "runner: {"), "}")
			body = strings.Replace(twoClients, "runner: {resources: {max: {cpus: 4,", "runner: {resources: {max: {"+kv+", cpus: 4,", 1)
		}
		_, err := resolveFile(t, body, nil, nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want error containing %q, got %v", extra, want, err)
		}
	}
	good := base + "user: gha-scaleset\nnetwork: {allow: ['10.20.0.15:5443', 10.30.0.0/24]}\n"
	ps, err := resolveFile(t, good, nil, []string{"--aux.gloss.runner.resources.max.diskMB=20480", "--aux.gloss.limits.cpus=6"})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps.Profiles {
		if p.ID == "gloss" && (p.Config.Run.Resources.Max.DiskMB != 20480 || p.Config.Limits.CPUs != 6 || p.Config.Run.Resources.Max.IOWriteMBps != 200) {
			t.Fatalf("gloss: %+v %+v", p.Config.Run, p.Config.Limits)
		}
	}
	if ps.User != "gha-scaleset" || len(ps.Network.Allow) != 2 || ps.Limits.CPUs != 12 {
		t.Fatalf("root: user=%q allow=%v limits=%+v", ps.User, ps.Network.Allow, ps.Limits)
	}
}
