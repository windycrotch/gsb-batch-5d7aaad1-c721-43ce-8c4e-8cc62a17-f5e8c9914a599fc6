package config

import (
	"os"
	"strings"
	"testing"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

// withBackend makes runner.runtime "bare" resolve to caps for one test.
func withBackend(t *testing.T, caps runtime.Capabilities) {
	t.Helper()
	old := capabilitiesOf
	capabilitiesOf = func(n string) (runtime.Capabilities, bool) {
		if n == "bare" {
			return caps, true
		}
		return old(n)
	}
	t.Cleanup(func() { capabilitiesOf = old })
}

func resolveBody(t *testing.T, caps Capabilities, body string) error {
	t.Helper()
	c := Default()
	if err := LoadFile(c, write(t, volBase+body)); err != nil {
		return err
	}
	_, err := ResolveFor(caps, c, nil, nil)
	return err
}

func TestRuntimeEnumAndUnknownName(t *testing.T) {
	if got := strings.Join(runtime.Names(), ","); got != "host,runc,sysbox-runc" {
		t.Fatalf("registered backends %v", got)
	}
	err := resolveBody(t, CapabilitiesFor("linux"), "runner: {runtime: kata}\n")
	if err == nil || !strings.Contains(err.Error(), `runner.runtime: "kata" is not one of host|runc|sysbox-runc`) {
		t.Fatalf("unknown runtime: %v", err)
	}
	if err := resolveBody(t, CapabilitiesFor("linux"), "runner: {runtime: sysbox-runc}\n"); err != nil {
		t.Fatalf("sysbox-runc: %v", err)
	}
	var o option
	for _, x := range options {
		if x.key == "runner.runtime" {
			o = x
		}
	}
	if e := o.choiceList(); strings.Join(e, ",") != "host,runc,sysbox-runc" || o.schema()["enum"] == nil {
		t.Fatalf("runner.runtime enum %v", e)
	}
}

func TestBackendCapabilityRejections(t *testing.T) {
	full := runtime.Capabilities{LiveVolumes: true, StartVolumes: true, NoexecVolumes: true, DiskCap: true, Floors: true, IOLimits: true}
	linux := CapabilitiesFor("linux")
	for _, tc := range []struct {
		name string
		off  func(*runtime.Capabilities)
		body string
		want string
	}{
		{"live", func(c *runtime.Capabilities) { c.LiveVolumes = false }, "volumes: {repo: {hostPath: /srv/r}}\n",
			"volumes.repo: per-job volumes are not supported by runtime bare"},
		{"start", func(c *runtime.Capabilities) { c.StartVolumes = false }, "volumes: {shared: {hostPath: /srv/s}}\n",
			"volumes.shared: host volumes are not supported by runtime bare"},
		{"noexec", func(c *runtime.Capabilities) { c.NoexecVolumes = false }, "volumes: {data: {hostPath: /opt/d, mountPath: /mnt/d, mode: rw}}\n",
			"volumes.data.mode: noexec/nosuid/nodev volumes are not supported by runtime bare"},
		{"disk", func(c *runtime.Capabilities) { c.DiskCap = false }, "runner: {runtime: bare, allowedRuntimes: [bare], resources: {max: {diskMB: 2048}}}\n",
			"runner.resources.max.diskMB: a runner disk cap is not supported by runtime bare"},
		{"floors", func(c *runtime.Capabilities) { c.Floors = false }, "runner: {runtime: bare, allowedRuntimes: [bare], resources: {min: {cpus: 1}}}\n",
			"runner.resources.min: resource floors are not supported by runtime bare"},
		{"io", func(c *runtime.Capabilities) { c.IOLimits = false }, "runner: {runtime: bare, allowedRuntimes: [bare], resources: {max: {ioReadMBps: 10}}}\n",
			"runner.resources.max.io*: IO limits are not supported by runtime bare"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := full
			withBackend(t, caps)
			body := tc.body
			if !strings.HasPrefix(body, "runner:") {
				body = "runner: {runtime: bare, allowedRuntimes: [bare]}\n" + body
			}
			if err := resolveBody(t, linux, body); err != nil {
				t.Fatalf("full caps rejected: %v", err)
			}
			tc.off(&caps)
			withBackend(t, caps)
			err := resolveBody(t, linux, body)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestBackendChecksDeferToOS(t *testing.T) {
	// macOS lacks per-job volumes and staging itself: only the OS message.
	withBackend(t, runtime.Capabilities{StartVolumes: true})
	err := resolveBody(t, CapabilitiesFor("darwin"), "runner: {runtime: bare, allowedRuntimes: [bare]}\nvolumes: {repo: {hostPath: /srv/r}}\n")
	if err == nil || strings.Contains(err.Error(), "runtime bare") || !strings.Contains(err.Error(), "not supported on darwin") {
		t.Fatalf("got %v", err)
	}
}

func TestRuntimeNameWithEmptyRegistry(t *testing.T) {
	old := capabilitiesOf
	capabilitiesOf = func(string) (runtime.Capabilities, bool) { return runtime.Capabilities{}, false }
	t.Cleanup(func() { capabilitiesOf = old })
	if err := checkRuntimeName("x"); err == nil || !strings.Contains(err.Error(), "runner.runtime") {
		t.Fatalf("got %v", err)
	}
}

func TestRuntimesHelp(t *testing.T) {
	h := RuntimesHelp()
	for _, w := range []string{"Runtimes (runner.runtime, per profile", "sysbox-runc: isolation container+userns", "nested namespaces (bwrap) NO", "per-job volumes yes"} {
		if !strings.Contains(h, w) {
			t.Errorf("runtimes help lacks %q:\n%s", w, h)
		}
	}
}

func TestReadmeRuntimesTableUpToDate(t *testing.T) {
	b, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	const begin, end = "<!-- runtimes:begin -->\n", "<!-- runtimes:end -->"
	s := string(b)
	i, j := strings.Index(s, begin), strings.Index(s, end)
	if i < 0 || j < i {
		t.Fatal("README.md lacks the runtimes markers")
	}
	want := RuntimesMarkdown()
	if got := s[i+len(begin) : j]; got != want {
		if os.Getenv("UPDATE_README") != "" {
			if err := os.WriteFile("../../README.md", []byte(s[:i+len(begin)]+want+s[j:]), 0o644); err != nil {
				t.Fatal(err)
			}
			return
		}
		t.Fatalf("README.md runtimes table is stale (UPDATE_README=1 go test ./internal/config -run Readme):\n%s", want)
	}
}

// rfc GHA-017: the root runner.allowedRuntimes gate.
func TestAllowedRuntimesGate(t *testing.T) {
	linux := CapabilitiesFor("linux")
	const aux = "aux:\n  trusted:\n    url: https://github.com/bigbadbyte\n    name: trusted\n    labels: [trusted-nested]\n    runner: {runtime: runc}\n    volumes: {repo: {hostPath: \"\"}, workflow: {hostPath: \"\"}}\n"
	err := resolveBody(t, linux, aux)
	if err == nil || !strings.Contains(err.Error(), `aux.trusted.runner.runtime: "runc" is not in the root runner.allowedRuntimes [sysbox-runc]`) {
		t.Fatalf("runc without ack: %v", err)
	}
	if err := resolveBody(t, linux, "runner: {allowedRuntimes: [sysbox-runc, runc]}\n"+aux); err != nil {
		t.Fatalf("runc with ack: %v", err)
	}
	err = resolveBody(t, linux, "runner: {allowedRuntimes: [sysbox-runc, kata]}\n")
	if err == nil || !strings.Contains(err.Error(), `runner.allowedRuntimes: "kata" is not one of`) {
		t.Fatalf("unknown allowed runtime: %v", err)
	}
	// root on runc too, then the default profile is the one named
	err = resolveBody(t, linux, "runner: {runtime: runc}\nvolumes: {repo: {hostPath: \"\"}, workflow: {hostPath: \"\"}}\n")
	if err == nil || !strings.Contains(err.Error(), "runner.runtime: \"runc\" is not in the root") || strings.Contains(err.Error(), "aux.default") {
		t.Fatalf("root runc without ack: %v", err)
	}
	// runc has no per-job volumes: rejected naming the key
	err = resolveBody(t, linux, "runner: {runtime: runc, allowedRuntimes: [runc]}\nvolumes: {repo: {hostPath: /srv/r}}\n")
	if err == nil || !strings.Contains(err.Error(), "volumes.repo: per-job volumes are not supported by runtime runc") {
		t.Fatalf("runc per-job volumes: %v", err)
	}
}

// rfc GHA-017: runtime host needs the daemon to stay root; no per-job volumes.
func TestHostRuntimeConfig(t *testing.T) {
	linux := CapabilitiesFor("linux")
	base := "runner: {runtime: host, allowedRuntimes: [sysbox-runc, host]}\nvolumes: {repo: {hostPath: \"\"}, workflow: {hostPath: \"\"}}\n"
	if err := resolveBody(t, linux, base); err != nil {
		t.Fatalf("host: %v", err)
	}
	if err := resolveBody(t, linux, base+"user: gha\n"); err != nil { // rfc GHA-026: privilege helper
		t.Fatalf("host + user: %v", err)
	}
	err := resolveBody(t, linux, "runner: {runtime: host, allowedRuntimes: [host], resources: {max: {memoryMB: 1024, diskMB: 2048}}}\nvolumes: {repo: {hostPath: \"\"}, workflow: {hostPath: \"\"}}\n")
	if err == nil || !strings.Contains(err.Error(), "runner.resources.max.diskMB: a runner disk cap is not supported by runtime host") {
		t.Fatalf("host + diskMB: %v", err)
	}
}

func TestSandboxConfig(t *testing.T) {
	linux := CapabilitiesFor("linux")
	r, err := resolveFileWith(t, linux, "runner: {sandbox: {tmpMB: 512, tmpNoexec: true, shmMB: 256, readOnly: [/etc/ssl]}}\n")
	if err != nil {
		t.Fatal(err)
	}
	sb := r.Profiles[0].Run.Sandbox
	if sb.TmpMB != 512 || !sb.TmpNoexec || sb.ShmMB != 256 || sb.ReadOnly[0] != "/etc/ssl" || sb.Host.Dir != "/var/lib/runbox-host-runners" {
		t.Fatalf("%+v", sb)
	}
	for body, want := range map[string]string{
		"runner: {sandbox: {tmpNoexec: true}}\n":       "runner.sandbox.tmpNoexec: needs runner.sandbox.tmpMB > 0 with runtime sysbox-runc",
		"runner: {sandbox: {readOnly: [etc]}}\n":       "runner.sandbox.readOnly: \"etc\"",
		"runner: {sandbox: {host: {dir: /tmp/x}}}\n":   "runner.sandbox.host.dir: \"/tmp/x\" is under /tmp",
		"runner: {sandbox: {host: {dir: relative}}}\n": "runner.sandbox.host.dir: \"relative\"",
		"runner: {sandbox: {tmpMB: -1}}\n":             "runner.sandbox: tmpMB, shmMB, host.runMB >= 0",
	} {
		if err := resolveBody(t, linux, body); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", body, want, err)
		}
	}
	// host may use noexec /tmp without a size (its /tmp is always a tmpfs)
	if err := resolveBody(t, linux, "runner: {runtime: host, allowedRuntimes: [host], sandbox: {tmpNoexec: true}}\nvolumes: {repo: {hostPath: \"\"}, workflow: {hostPath: \"\"}}\n"); err != nil {
		t.Fatalf("host tmpNoexec: %v", err)
	}
	// host.dir is root only
	if err := resolveBody(t, linux, "aux:\n  p:\n    url: https://github.com/x\n    name: p\n    runner: {sandbox: {host: {dir: /srv/x}}}\n"); err == nil || !strings.Contains(err.Error(), "global") {
		t.Fatalf("host.dir per profile: %v", err)
	}
}

func resolveFileWith(t *testing.T, caps Capabilities, body string) (*Resolved, error) {
	t.Helper()
	c := Default()
	if err := LoadFile(c, write(t, volBase+body)); err != nil {
		return nil, err
	}
	return ResolveFor(caps, c, nil, nil)
}

func TestStickyConfig(t *testing.T) {
	linux := CapabilitiesFor("linux")
	if err := resolveBody(t, linux, "maxRunners: 1\nrunner: {sticky: {enabled: true}}\n"); err != nil {
		t.Fatalf("sticky: %v", err)
	}
	if err := resolveBody(t, linux, "maxRunners: 2\nrunner: {sticky: {enabled: true}}\n"); err == nil || !strings.Contains(err.Error(), "runner.sticky.enabled: needs maxRunners: 1") {
		t.Fatalf("sticky + maxRunners 2: %v", err)
	}
	withBackend(t, runtime.Capabilities{StartVolumes: true})
	if err := resolveBody(t, linux, "maxRunners: 1\nrunner: {runtime: bare, allowedRuntimes: [bare], sticky: {enabled: true}}\n"); err == nil ||
		!strings.Contains(err.Error(), "runner.sticky.enabled: not supported by runtime bare") {
		t.Fatalf("sticky on a runtime without it: %v", err)
	}
}
