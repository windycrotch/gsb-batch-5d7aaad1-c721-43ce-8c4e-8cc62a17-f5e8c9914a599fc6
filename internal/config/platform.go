package config

// Platform support.
//
// runbox itself is portable Go: it talks to GitHub and to a Docker API.
// Two features need the daemon to perform mounts in the SAME Linux kernel that
// runs the runner containers, which is only the case when the daemon runs on a
// Linux host:
//
//   - per-job volumes (volumes.repo, volumes.workflow): attached into a running
//     container with open_tree/mount_setattr/move_mount (ID-mapped mounts)
//   - volume modes needing host staging mounts: noexec (mode without x) and the
//     nosuid,nodev that managed volumes always get
//
// On macOS the daemon talks to a Docker engine inside a Linux VM (OrbStack,
// Colima, Lima, Docker Desktop); it cannot mount into that VM's kernel. There,
// the resolver rejects those settings with an explicit error instead of failing
// later at job time.

import (
	"fmt"
	goruntime "runtime"
	"strings"
)

// Capabilities of the OS the daemon runs on.
type Capabilities struct {
	OS           string
	JobVolumes   bool // volumes.repo / volumes.workflow
	StagedMounts bool // noexec modes, nosuid/nodev on managed volumes
	DNSForwarder bool // runner.dns.use: forwarder (rfc GHA-018: on the runner bridge's host)
}

// HostCapabilities returns the capabilities of the current OS.
func HostCapabilities() Capabilities { return CapabilitiesFor(goruntime.GOOS) }

// CapabilitiesFor returns the capabilities of a GOOS.
func CapabilitiesFor(goos string) Capabilities {
	linux := goos == "linux"
	return Capabilities{OS: goos, JobVolumes: linux, StagedMounts: linux, DNSForwarder: linux}
}

// checkPlatform rejects settings the daemon can't honour on this OS.
func (caps Capabilities) check(profile string, c *Config) []error {
	if caps.JobVolumes && caps.StagedMounts {
		return nil
	}
	pfx := ""
	if profile != DefaultProfile {
		pfx = "aux." + profile + "."
	}
	var errs []error
	for _, n := range []string{VolRepo, VolWorkflow} {
		if v := c.Volumes.Get(n); v.HostPath != "" && !caps.JobVolumes {
			errs = append(errs, fmt.Errorf("%svolumes.%s: per-job volumes are not supported on %s (they need host mounts into the "+
				"runner's Linux kernel; run runbox on Linux, e.g. inside the Docker VM, to use them). Set hostPath: \"\" to disable",
				pfx, n, caps.OS))
		}
	}
	if !caps.StagedMounts {
		errs = append(errs, caps.checkNoexec(pfx, c.Volumes)...)
	}
	return errs
}

// checkNoexec: without staged mounts a volume can't be noexec.
func (caps Capabilities) checkNoexec(pfx string, vs VolumesConfig) []error {
	var errs []error
	for n, v := range vs {
		if v.HostPath == "" || n == VolRepo || n == VolWorkflow { // job volumes: reported by check
			continue
		}
		p, err := ParseMode(v.Mode)
		if err != nil || p.Exec { // bad mode: reported by validate()
			continue
		}
		errs = append(errs, fmt.Errorf("%svolumes.%s.mode %q: noexec (mode without x) is not supported on %s; use %q (read-only still works)",
			pfx, n, v.Mode, caps.OS, withExec(p)))
	}
	return errs
}

func withExec(p Perm) string {
	p.Exec = true
	return p.String()
}

// PlatformHelp documents platform differences for -h.
func PlatformHelp() string {
	c := HostCapabilities()
	yes := func(b bool) string {
		if b {
			return "yes"
		}
		return "NO"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Platform: this binary runs on %s.\n", c.OS)
	fmt.Fprintf(&b, "  per-job volumes (repo, workflow) .......... %s\n", yes(c.JobVolumes))
	fmt.Fprintf(&b, "  volume mode without x (noexec) ............ %s\n", yes(c.StagedMounts))
	fmt.Fprintf(&b, "  nosuid,nodev on the shared volume ......... %s\n", yes(c.StagedMounts))
	linux := c.OS == "linux"
	fmt.Fprintf(&b, "  network + firewall setup (root) ........... %s\n", yes(linux))
	fmt.Fprintf(&b, "  user: (drop privileges after setup) ....... %s\n", yes(linux))
	fmt.Fprintf(&b, "  runner disk cap, registry cache disk image  %s\n", yes(linux))
	fmt.Fprintf(&b, "  runner.resources.min floors (memory.low) .. %s\n", yes(linux))
	fmt.Fprintf(&b, "  limits.* slices, runner.io* limits ........ %s\n", yes(linux))
	fmt.Fprintf(&b, "  per-runner resource metrics (cgroup v2) ... %s\n", yes(linux))
	fmt.Fprintf(&b, "  runner DNS forwarder (runner.dns) ......... %s\n", yes(c.DNSForwarder))
	fmt.Fprintf(&b, "  metrics.runLabels, metrics.perRun ......... %s\n", yes(linux))
	b.WriteString(`  Everything else (profiles, labels, maxRunners/cpus/memory, shared and extra
  volumes with rwx/rx/rw/r... modes incl. read-only, core metrics) works on every platform.
  On macOS the daemon drives a Docker engine inside a Linux VM (OrbStack, Colima,
  Lima): runners are Linux containers there. For Sysbox isolation the VM must run
  Sysbox; for the features marked NO, run runbox inside that Linux VM instead.
`)
	return b.String()
}
