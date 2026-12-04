package config

// Runtime backend checks (rfc GHA-022). runner.runtime names a registered
// backend (internal/runtime registry); each backend declares what it can do.
// The effective capabilities of a profile are the OS's (platform.go)
// intersected with its backend's: the OS checks run first with their own
// messages, then every configured feature the backend lacks is rejected
// here, naming the key. Config reads the registry only (runtime.Names,
// runtime.CapabilitiesOf), so it never imports a backend package.

import (
	"fmt"
	"strings"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

// capabilitiesOf reads the backend registry (a variable so tests can check
// a backend lacking a capability without registering it in the enum).
var capabilitiesOf = runtime.CapabilitiesOf

// checkRuntimeName: runner.runtime must be a registered backend.
func checkRuntimeName(name string) error {
	if _, ok := capabilitiesOf(name); ok {
		return nil
	}
	have := strings.Join(runtime.Names(), "|")
	if have == "" {
		have = "(none registered in this build)"
	}
	return fmt.Errorf("runner.runtime: %q is not one of %s", name, have)
}

// checkAllowedRuntimes: root runner.allowedRuntimes names registered
// backends only (it's the gate, rfc GHA-017).
func checkAllowedRuntimes(allowed []string) []error {
	var errs []error
	for _, n := range allowed {
		if _, ok := capabilitiesOf(n); !ok {
			errs = append(errs, fmt.Errorf("runner.allowedRuntimes: %q is not one of %s", n, strings.Join(runtime.Names(), "|")))
		}
	}
	return errs
}

// checkRuntimeAllowed: a profile's runner.runtime must be in the root
// runner.allowedRuntimes (the acknowledgement gate, rfc GHA-017).
func checkRuntimeAllowed(profile string, c *Config, allowed []string) error {
	if _, ok := capabilitiesOf(c.Run.Runtime); !ok {
		return nil // reported by checkRuntimeName
	}
	for _, a := range allowed {
		if a == c.Run.Runtime {
			return nil
		}
	}
	key := "runner.runtime"
	if profile != DefaultProfile {
		key = "aux." + profile + "." + key
	}
	return fmt.Errorf("%s: %q is not in the root runner.allowedRuntimes [%s]; add it there to acknowledge that %s runners are not isolated from the host like sysbox-runc runners",
		key, c.Run.Runtime, strings.Join(allowed, ","), c.Run.Runtime)
}

// checkBackend rejects a profile's features its runtime backend lacks.
// Features the OS already lacks are reported by Capabilities.check only.
func (caps Capabilities) checkBackend(profile string, c *Config) []error {
	rc, ok := capabilitiesOf(c.Run.Runtime)
	if !ok { // reported once by checkRuntimeName
		return nil
	}
	pfx := ""
	if profile != DefaultProfile {
		pfx = "aux." + profile + "."
	}
	var errs []error
	for _, m := range append(caps.backendVolumeGaps(rc, c.Volumes), resourceGaps(rc, c.Run.Resources)...) {
		errs = append(errs, fmt.Errorf("%s%s not supported by runtime %s", pfx, m, c.Run.Runtime))
	}
	if c.Run.Sticky.Enabled && !rc.Sticky {
		errs = append(errs, fmt.Errorf("%srunner.sticky.enabled: not supported by runtime %s", pfx, c.Run.Runtime))
	}
	if c.Run.Sticky.Enabled && c.MaxRunners != 1 {
		errs = append(errs, fmt.Errorf("%srunner.sticky.enabled: needs maxRunners: 1 (one kept state, used by one runner at a time), have %d", pfx, c.MaxRunners))
	}
	if sb := c.Run.Sandbox; sb.TmpNoexec && sb.TmpMB == 0 && !rc.DaemonRoot {
		errs = append(errs, fmt.Errorf("%srunner.sandbox.tmpNoexec: needs runner.sandbox.tmpMB > 0 with runtime %s (/tmp is on the container's disk otherwise)", pfx, c.Run.Runtime))
	}
	return errs
}

// backendVolumeGaps: "key: what are" for each configured volume feature
// the backend lacks (and the OS has).
func (caps Capabilities) backendVolumeGaps(rc runtime.Capabilities, vs VolumesConfig) []string {
	var out []string
	for _, n := range []string{VolRepo, VolWorkflow} {
		if vs.Get(n).HostPath != "" && caps.JobVolumes && !rc.LiveVolumes {
			out = append(out, "volumes."+n+": per-job volumes are")
		}
	}
	for _, x := range vs.Clones() {
		if !rc.ClonedVolumes {
			out = append(out, "volumes."+x.Name+": cloned volumes are")
		}
	}
	for _, n := range startVolumeNames(vs) {
		switch {
		case !rc.StartVolumes:
			out = append(out, "volumes."+n+": host volumes are")
		case caps.StagedMounts && !rc.NoexecVolumes && needsStaging(n, vs.Get(n)):
			out = append(out, "volumes."+n+".mode: noexec/nosuid/nodev volumes are")
		}
	}
	return out
}

// resourceGaps: "key: what is/are" for each configured resource feature
// the backend lacks.
func resourceGaps(rc runtime.Capabilities, r Resources) []string {
	var out []string
	if (r.Max.DiskMB > 0 || r.Min.DiskMB > 0) && !rc.DiskCap {
		out = append(out, "runner.resources.max.diskMB: a runner disk cap is")
	}
	if (r.Min.CPUs > 0 || r.Min.MemoryMB > 0) && !rc.Floors {
		out = append(out, "runner.resources.min: resource floors are")
	}
	m := r.Max
	if (m.IOReadMBps > 0 || m.IOWriteMBps > 0 || m.IOReadIOPS > 0 || m.IOWriteIOPS > 0) && !rc.IOLimits {
		out = append(out, "runner.resources.max.io*: IO limits are")
	}
	return out
}

// startVolumeNames: the configured volumes mounted at start (shared, extra).
func startVolumeNames(vs VolumesConfig) []string {
	var out []string
	if vs.Shared().HostPath != "" {
		out = append(out, VolShared)
	}
	for _, x := range vs.Extra() {
		out = append(out, x.Name)
	}
	return out
}

// needsStaging: the shared volume always gets nosuid,nodev; any volume
// whose mode lacks x needs noexec.
func needsStaging(name string, v Volume) bool {
	if name == VolShared {
		return true
	}
	p, err := ParseMode(v.Mode)
	return err == nil && !p.Exec
}

// RuntimesHelp documents the registered runner.runtime backends for -h,
// generated from the registry so it can't go stale.
func RuntimesHelp() string {
	yes := func(b bool) string {
		if b {
			return "yes"
		}
		return "NO"
	}
	var b strings.Builder
	b.WriteString("Runtimes (runner.runtime, per profile; root runner.allowedRuntimes lists which may be used, default sysbox-runc):\n")
	for _, n := range runtime.Names() {
		c, _ := capabilitiesOf(n)
		fmt.Fprintf(&b, "  %s: isolation %s, nested docker %s, nested namespaces (bwrap) %s,\n", n, c.Isolation, yes(c.NestedDocker), yes(c.NestedNamespaces))
		fmt.Fprintf(&b, "    per-job volumes %s, host volumes %s (noexec %s), disk cap %s, floors %s, IO limits %s, stats %s\n",
			yes(c.LiveVolumes), yes(c.StartVolumes), yes(c.NoexecVolumes), yes(c.DiskCap), yes(c.Floors), yes(c.IOLimits), yes(c.Stats))
		if c.DaemonRoot {
			b.WriteString("    needs root at every runner start: with user:, the root parent serves those operations (privilege helper)\n")
		}
	}
	b.WriteString(`  sysbox-runc: root in the runner is not root on the host (user namespace).
  runc, host: protected from accidents (no host block devices, read-only /sys and
  kernel sysctls, no module loading; rm -rf / only hits the runner) but a job can
  escape on purpose: trusted jobs only, on their own labels (examples/15, 16).
`)
	return b.String()
}

// RuntimesMarkdown is the README runtime table (between the
// <!-- runtimes:begin/end --> markers); a test fails when it is stale.
func RuntimesMarkdown() string {
	yes := func(b bool) string {
		if b {
			return "yes"
		}
		return "**no**"
	}
	names := runtime.Names()
	var b strings.Builder
	b.WriteString("| Capability |")
	for _, n := range names {
		fmt.Fprintf(&b, " `%s` |", n)
	}
	b.WriteString("\n|---|" + strings.Repeat("---|", len(names)) + "\n")
	rows := []struct {
		label string
		get   func(runtime.Capabilities) string
	}{
		{"Isolation", func(c runtime.Capabilities) string { return string(c.Isolation) }},
		{"Nested Docker (own `dockerd`)", func(c runtime.Capabilities) string { return yes(c.NestedDocker) }},
		{"Nested namespaces in jobs (bwrap)", func(c runtime.Capabilities) string { return yes(c.NestedNamespaces) }},
		{"`volumes.repo`, `volumes.workflow` (per-job)", func(c runtime.Capabilities) string { return yes(c.LiveVolumes) }},
		{"`volumes.shared`, extra volumes", func(c runtime.Capabilities) string { return yes(c.StartVolumes) }},
		{"noexec/nosuid/nodev volumes", func(c runtime.Capabilities) string { return yes(c.NoexecVolumes) }},
		{"`runner.resources.max.diskMB`", func(c runtime.Capabilities) string { return yes(c.DiskCap) }},
		{"`runner.resources.min` floors", func(c runtime.Capabilities) string { return yes(c.Floors) }},
		{"`runner.resources.max.io*`", func(c runtime.Capabilities) string { return yes(c.IOLimits) }},
		{"Per-runner resource metrics", func(c runtime.Capabilities) string { return yes(c.Stats) }},
		{"`runner.sticky` (state kept between jobs)", func(c runtime.Capabilities) string { return yes(c.Sticky) }},
		{"With `user:`", func(c runtime.Capabilities) string {
			if c.DaemonRoot {
				return "yes (root parent serves runner starts)"
			}
			return "yes"
		}},
	}
	for _, r := range rows {
		b.WriteString("| " + r.label + " |")
		for _, n := range names {
			c, _ := capabilitiesOf(n)
			b.WriteString(" " + r.get(c) + " |")
		}
		b.WriteString("\n")
	}
	return b.String()
}
