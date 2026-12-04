package config

import (
	"strings"
	"testing"
)

func TestParseMode(t *testing.T) {
	ok := map[string]Perm{
		"rwx": {true, true, true}, "rx": {true, false, true}, "r": {true, false, false}, "rw": {true, true, false},
		"r-x": {true, false, true}, "xr": {true, false, true},
		"7": {true, true, true}, "5": {true, false, true}, "4": {true, false, false}, "6": {true, true, false},
	}
	for in, want := range ok {
		if got, err := ParseMode(in); err != nil || got != want {
			t.Errorf("ParseMode(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "w", "x", "wx", "3", "0", "8", "rwxs", "600", "755", "read"} {
		if _, err := ParseMode(bad); err == nil {
			t.Errorf("ParseMode(%q) accepted", bad)
		}
	}
}

const volBase = `
url: https://github.com/bigbadbyte
app: {clientID: Iv1.abc, installationID: 42, privateKeyFile: KEY}
`

func TestVolumeDefaults(t *testing.T) {
	c, err := Load(write(t, volBase+`volumes:
  shared: {hostPath: /srv/gha/shared}
  repo: {hostPath: /srv/gha/repos, mode: rx}
  tools: {hostPath: /opt/ci-tools, mountPath: /opt/tools}
`))
	if err != nil {
		t.Fatal(err)
	}
	if v := c.Volumes.Shared(); v.Mode != "rwx" || v.MountPath != "/mnt/shared" {
		t.Errorf("shared defaults %+v", v)
	}
	if v := c.Volumes.Repo(); v.Mode != "rx" {
		t.Errorf("repo mode override %+v", v)
	}
	if v := c.Volumes.Get("tools"); v.Mode != "rx" || v.Unsafe {
		t.Errorf("extra defaults %+v", v)
	}
	ex := c.Volumes.Extra()
	if len(ex) != 1 || ex[0].Name != "tools" {
		t.Errorf("extra list %+v", ex)
	}
}

func TestUnsafeRequiredForHostAccess(t *testing.T) {
	for _, hp := range []string{"/var/run/docker.sock", "/run/containerd/containerd.sock", "/proc", "/sys/fs/cgroup", "/dev/kvm",
		"/", "/etc", "/var/lib/docker", "/home/bbb/.ssh", "/srv/x/agent.sock"} {
		body := volBase + "volumes: {hostx: {hostPath: " + hp + ", mountPath: /mnt/hostx}}\n"
		if _, err := Load(write(t, body)); err == nil || !strings.Contains(err.Error(), "unsafe: true") {
			t.Errorf("%s without unsafe: got %v", hp, err)
		}
		body = volBase + "volumes: {hostx: {hostPath: " + hp + ", mountPath: /mnt/hostx, unsafe: true}}\n"
		if _, err := Load(write(t, body)); err != nil {
			t.Errorf("%s with unsafe should load: %v", hp, err)
		}
	}
	// ordinary paths need no unsafe
	for _, hp := range []string{"/opt/ci-tools", "/srv/models", "/data/cache.tar"} {
		if _, err := Load(write(t, volBase+"volumes: {x: {hostPath: "+hp+", mountPath: /mnt/x}}\n")); err != nil {
			t.Errorf("%s: %v", hp, err)
		}
	}
}

func TestExtraVolumeValidation(t *testing.T) {
	bad := map[string]string{
		"volumes: {x: {hostPath: /opt/a}}":                                                       "absolute",
		"volumes: {x: {hostPath: /opt/a, mountPath: /home/runner}}":                              "reserved",
		"volumes: {x: {hostPath: /opt/a, mountPath: /mnt/x, mode: w}}":                           "read is required",
		"volumes: {Bad_Name: {hostPath: /opt/a, mountPath: /mnt/x}}":                             "volume name",
		"volumes: {x: {hostPath: /opt/a, mountPath: /mnt/x, bogus: 1}}":                          "bogus",
		"volumes: {shared: {hostPath: /srv/s}, x: {hostPath: /opt/a, mountPath: /mnt/shared/x}}": "contain each other",
		"volumes: {repo: {hostPath: /srv/r}, x: {hostPath: /srv/r/sub, mountPath: /mnt/x}}":      "contain each other",
	}
	for body, want := range bad {
		_, err := Load(write(t, volBase+body+"\n"))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", body, want, err)
		}
	}
	// two extra volumes may share host paths (e.g. same dir ro and rw elsewhere)
	if _, err := Load(write(t, volBase+"volumes: {a: {hostPath: /opt/a, mountPath: /mnt/a}, b: {hostPath: /opt/a, mountPath: /mnt/b, mode: r}}\n")); err != nil {
		t.Errorf("extra volumes sharing a host path: %v", err)
	}
}

func TestProfileMergesVolumeFields(t *testing.T) {
	r, err := resolveFile(t, volBase+`volumes:
  repo: {hostPath: /srv/gha/repos}
  tools: {hostPath: /opt/ci-tools, mountPath: /opt/tools}
aux:
  gloss:
    url: https://github.com/gloss
    name: gloss-ci
    volumes:
      repo: {mode: rx}              # inherit hostPath, change mode only
      tools: {hostPath: ""}         # disable an inherited extra volume
      models: {hostPath: /srv/models, mountPath: /mnt/models, mode: r}
`, nil, []string{"--aux.gloss.volumes.models.mode", "rx", "--volumes.tools.mode=rwx"})
	if err != nil {
		t.Fatal(err)
	}
	d, g := profile(t, r, "default"), profile(t, r, "gloss")
	if v := g.Volumes.Repo(); v.HostPath != "/srv/gha/repos" || v.Mode != "rx" {
		t.Errorf("gloss repo %+v", v)
	}
	if v := d.Volumes.Repo(); v.Mode != "rwx" {
		t.Errorf("default repo changed by profile: %+v", v)
	}
	if len(g.Volumes.Extra()) != 1 || g.Volumes.Extra()[0].Name != "models" || g.Volumes.Get("models").Mode != "rx" {
		t.Errorf("gloss extra %+v", g.Volumes.Extra())
	}
	if v := d.Volumes.Get("tools"); v.Mode != "rwx" || len(d.Volumes.Extra()) != 1 {
		t.Errorf("root flag not applied / profile volume leaked: %+v %+v", v, d.Volumes.Extra())
	}
}

func TestVolumeFlagsAndEnv(t *testing.T) {
	rest, ov, err := RootVolumeArgs([]string{"--name", "x", "--volumes.sock.hostPath", "/var/run/docker.sock", "--volumes.sock.unsafe=true", "--volumes.sock.mountPath", "/var/run/docker.sock"})
	if err != nil || len(ov) != 3 || strings.Join(rest, " ") != "--name x" {
		t.Fatalf("args: %v %v %v", rest, ov, err)
	}
	if _, _, err := RootVolumeArgs([]string{"--volumes.sock.bogus", "1"}); err == nil {
		t.Error("unknown volume field accepted")
	}
	env, err := RootVolumeEnv([]string{"RUNBOX_VOLUMES_CI_TOOLS_HOSTPATH=/opt/t", "RUNBOX_VOLUMES_CI_TOOLS_MODE=r", "OTHER=1"})
	if err != nil || len(env) != 2 || env[0].Key != "volumes.ci-tools.hostPath" {
		t.Fatalf("env: %+v %v", env, err)
	}
	if _, err := RootVolumeEnv([]string{"RUNBOX_VOLUMES_X_NOPE=1"}); err == nil {
		t.Error("bad env accepted")
	}
	aux, err := AuxEnv([]string{"RUNBOX_AUX_GLOSS_VOLUMES_REPO_MODE=rx"})
	if err != nil || len(aux) != 1 || aux[0].Profile != "gloss" || aux[0].Key != "volumes.repo.mode" {
		t.Fatalf("aux env: %+v %v", aux, err)
	}
	c := Default()
	if err := ApplyRootVolumes(c, env, ov); err != nil {
		t.Fatal(err)
	}
	if v := c.Volumes.Get("sock"); !v.Unsafe || v.HostPath != "/var/run/docker.sock" {
		t.Errorf("flags not applied: %+v", v)
	}
}

func TestHelpDocumentsVolumes(t *testing.T) {
	h := VolumesHelp()
	for _, w := range []string{"shared", "repo", "workflow", "unsafe", "mode", "rwx/7", "noexec", "RUNBOX_VOLUMES_"} {
		if !strings.Contains(h, w) {
			t.Errorf("volume help lacks %q", w)
		}
	}
}

func TestPlatformRestrictionsOnMacOS(t *testing.T) {
	mac := CapabilitiesFor("darwin")
	resolve := func(body string) error {
		c := Default()
		if err := LoadFile(c, write(t, volBase+body)); err != nil {
			return err
		}
		_, err := ResolveFor(mac, c, nil, nil)
		return err
	}
	// allowed on macOS: shared + extra volumes with any mode that keeps x
	for _, ok := range []string{
		"volumes: {shared: {hostPath: /srv/gha/shared}}\n",
		"volumes: {tools: {hostPath: /opt/t, mountPath: /opt/t}}\n", // rx default
		"volumes: {data: {hostPath: /opt/d, mountPath: /mnt/d, mode: rwx}}\n",
		"volumes: {repo: {hostPath: \"\"}, workflow: {hostPath: \"\"}}\n", // disabled explicitly
	} {
		if err := resolve(ok); err != nil {
			t.Errorf("macOS should accept %q: %v", ok, err)
		}
	}
	bad := map[string]string{
		"volumes: {repo: {hostPath: /srv/gha/repos}}\n":                                                  "volumes.repo: per-job volumes are not supported on darwin",
		"volumes: {workflow: {hostPath: /srv/gha/wf}}\n":                                                 "volumes.workflow: per-job volumes are not supported on darwin",
		"volumes: {fixtures: {hostPath: /opt/f, mountPath: /mnt/f, mode: r}}\n":                          "noexec (mode without x) is not supported on darwin; use \"r-x\"",
		"volumes: {shared: {hostPath: /srv/s, mode: rw}}\n":                                              "volumes.shared.mode \"rw\": noexec",
		"aux:\n  gloss: {url: https://github.com/gloss, name: g, volumes: {repo: {hostPath: /srv/r}}}\n": "aux.gloss.volumes.repo",
	}
	for body, want := range bad {
		err := resolve(body)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: want %q, got %v", body, want, err)
		}
	}
	// same configs are fine on Linux
	for body := range bad {
		c := Default()
		if err := LoadFile(c, write(t, volBase+body)); err != nil {
			t.Fatal(err)
		}
		if _, err := ResolveFor(CapabilitiesFor("linux"), c, nil, nil); err != nil {
			t.Errorf("linux should accept %q: %v", body, err)
		}
	}
}
