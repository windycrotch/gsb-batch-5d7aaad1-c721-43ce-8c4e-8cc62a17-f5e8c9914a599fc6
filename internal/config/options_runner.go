package config

import "github.com/bigbadbyte/runbox/internal/runtime"

// timeoutOptions: runner.timeouts (rfc GHA-026), one runner's life on
// every runtime. All ceilings: a profile may only shorten them. Checked
// every 30s (housekeeping), so a runner may outlive a limit by up to that.
func timeoutOptions() []option {
	d := func(key, def, desc string, p func(*Config) *Duration) option {
		return mk("runner.timeouts."+key, kDuration, def, desc,
			func() (func(*Config, string) error, func(*Config) string) { return dur(p) })
	}
	return []option{
		d("start", "0s", "A runner whose image hasn't started its runner process this long after the runner was created (stuck image pull, registration or its dockerd) is replaced; GitHub then hands a waiting job to the replacement. 0 = off. Checked every 30s.",
			func(c *Config) *Duration { return &c.Run.Timeouts.Start }).unlimitedCeiling(),
		d("job", "0s", "A job running longer than this is stopped: its runner is removed (GitHub marks the job failed). 0 = off (GitHub's own job timeout applies). Checked every 30s.",
			func(c *Config) *Duration { return &c.Run.Timeouts.Job }).unlimitedCeiling(),
		d("idle", "30m", "Runners that never get a job are recycled after this long (above minRunners). Was runner.idleTimeout.",
			func(c *Config) *Duration { return &c.Run.Timeouts.Idle }).ceiling(),
		d("lifetime", "6h", "Hard cap on a runner's life from its creation, busy or not. Was runner.maxLifetime.",
			func(c *Config) *Duration { return &c.Run.Timeouts.Lifetime }).ceiling(),
		d("stop", "30s", "How long one removal attempt may take (stop, then kill); a failed attempt is retried and the runner keeps its slot. Sticky runners get at least 10m (their state is saved first).",
			func(c *Config) *Duration { return &c.Run.Timeouts.Stop }).ceiling(),
		d("admission", "0s", "A runner waiting longer than this for room (its runner.resources.min) logs a warning and counts in runbox_admission_overdue_total; it keeps waiting (nothing is evicted). 0 = never warn. Was runner.resources.maxWait.",
			func(c *Config) *Duration { return &c.Run.Timeouts.Admission }),
	}
}

// sandboxOptions: runner.sandbox (rfc GHA-026), the runner's filesystem.
func sandboxOptions() []option {
	return []option{
		mk("runner.sandbox.tmpMB", kInt, "0", "Size of the runner's /tmp (a tmpfs) in MiB; it counts against the runner's memory. 0 = the runtime's default (containers: /tmp on their disk; host: unbounded tmpfs).",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Run.Sandbox.TmpMB })
			}).minimum(0),
		mk("runner.sandbox.tmpNoexec", kBool, "false", "Mount /tmp noexec (needs tmpMB > 0 on container runtimes). Some build tools run binaries from /tmp.",
			func() (func(*Config, string) error, func(*Config) string) {
				return boolean(func(c *Config) *bool { return &c.Run.Sandbox.TmpNoexec })
			}),
		mk("runner.sandbox.shmMB", kInt, "0", "Size of the runner's /dev/shm in MiB. 0 = the runtime's default (Docker: 64 MiB; host: unbounded).",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Run.Sandbox.ShmMB })
			}).minimum(0),
		mk("runner.sandbox.readOnly", kStringList, "", "Paths inside the runner made read-only (absolute, e.g. /etc/ssl,/usr/local/share/ca-certificates): jobs can't change them, even as root in the runner.",
			func() (func(*Config, string) error, func(*Config) string) {
				return list(func(c *Config) *[]string { return &c.Run.Sandbox.ReadOnly })
			}),
		mk("runner.sticky.enabled", kBool, "false", "Keep this profile's runner state from job to job: root filesystem (installed packages), its Docker images/volumes and work dir (rfc GHA-026). Give the profile its own labels so only the repo/workflow it is meant for lands on it, and maxRunners: 1 (one state). Jobs then share state like volumes.shared: trusted workloads only. Reset: runbox -sticky-reset -profile <p>; also automatic when the runner image changes or a runner hit a timeout or failed to start.",
			func() (func(*Config, string) error, func(*Config) string) {
				return boolean(func(c *Config) *bool { return &c.Run.Sticky.Enabled })
			}),
		mk("runner.sandbox.host.dir", kString, "/var/lib/runbox-host-runners", "runtime host: where runner roots and the unpacked runner images live (an image takes ~2 GiB, one dir per runner). Must be an absolute path the daemon owns; not under /tmp, /proc, /sys, /dev, /run.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.Run.Sandbox.Host.Dir })
			}).root(),
		mk("runner.sandbox.host.runMB", kInt, "0", "runtime host: size of the runner's /run (tmpfs) in MiB; 0 = unbounded.",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.Run.Sandbox.Host.RunMB })
			}).root().minimum(0),
		mk("runner.sandbox.host.userns", kBool, "false", "runtime host: runners run in a user namespace (rfc GHA-026 §5). Root in the runner is an unprivileged uid on the host, so a deliberate escape is stopped; dockerd, nested and privileged containers, apt and bwrap still work. Needs Linux >= 5.11 and the line runbox-host-runners:1879048192:4194304 (or the 0.2x gha-host-runners one) in /etc/subuid and /etc/subgid (deploy/install.sh adds it; preflight checks it): 64 ranges of 65536 ids, one per running runner, so other tools never hand them out. Give such a profile its own labels: a job asking only for self-hosted may land on any profile.",
			func() (func(*Config, string) error, func(*Config) string) {
				return boolean(func(c *Config) *bool { return &c.Run.Sandbox.Host.Userns })
			}).root(),
	}
}

// runnerOptions: options for the runner container (image, isolation, registries, lifetimes).
func runnerOptions() []option {
	return []option{
		mk("runner.image", kString, DefaultRunnerImage, "Runner container image. Must contain the actions runner, its own dockerd and the runbox-entrypoint (see image/).",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.Run.Image })
			}),
		mk("runner.imageAuth.username", kString, "", "Registry user for pulling runner.image when it is private (rfc GHA-028; GHCR: any non-empty name). Needs a password (runner.imageAuth.password, passwordFile or env). The daemon pulls the runner image itself; these credentials never reach a runner or a job. Empty: anonymous pull.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.Run.ImageAuth.Username })
			}),
		mk("runner.imageAuth.password", kString, "", "Registry password or token for runner.image (GHCR: a token with read:packages). Prefer env RUNBOX_RUNNER_IMAGEAUTH_PASSWORD (aux: RUNBOX_AUX_<P>_RUNNER_IMAGEAUTH_PASSWORD) or passwordFile; set exactly one. Never printed by -print-config.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.Run.ImageAuth.Password })
			}).secretValue(),
		mk("runner.imageAuth.passwordFile", kString, "", "Path to the registry password/token for runner.image (root:root 0600; read by root, handed to the unprivileged daemon with user:).",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.Run.ImageAuth.PasswordFile })
			}),
		mk("runner.runtime", kString, "sysbox-runc", "Runtime runners run under (rfc GHA-017). sysbox-runc (default): unprivileged container with its own dockerd and a user namespace. runc: confined container without a user namespace (nested namespaces such as bwrap work; no host devices, read-only /sys). host: process tree on the host in a copy-on-write sandbox, as a systemd service (with user:, the root parent starts and stops them for the daemon). runc and host protect the host from accidents, not from a job escaping on purpose: trusted jobs only. Per profile; must be listed in the root runner.allowedRuntimes. See -h \"Runtimes\".",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.Run.Runtime })
			}).choicesFrom(runtime.Names),
		mk("runner.allowedRuntimes", kStringList, "sysbox-runc", "Runtimes any profile may use (runner.runtime). Listing runc or host acknowledges that their runners are not isolated from the host like sysbox-runc runners (a job with root in the runner can deliberately escape); the daemon then logs a WARN per such profile (rfc GHA-017).",
			func() (func(*Config, string) error, func(*Config) string) {
				return list(func(c *Config) *[]string { return &c.Run.AllowedRuntimes })
			}).root(),
		mk("runner.network", kString, "runbox", "Docker network runners attach to. Adopted if it exists, else created (first free /24 in 10.213.0.0/16); the daemon firewalls it at start (internet + DNS only; exceptions: network.allow).",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.Run.Network })
			}).root(),
		mk("runner.registryMirror", kString, "", "Optional registry mirror for the runners' dockerd, e.g. http://10.213.0.1:5000.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.Run.RegistryMirror })
			}),
		mk("runner.registries", kStringList, "", "Registries whose pulls go through the registry cache (needs registryCache.enabled), e.g. docker.io,ghcr.io,quay.io. Others go direct. Image names decide the registry (busybox = docker.io). Empty/null: no registry cache for this profile.",
			func() (func(*Config, string) error, func(*Config) string) {
				return list(func(c *Config) *[]string { return &c.Run.Registries })
			}),
		mk("runner.namePrefix", kString, "", "Runner/container name prefix (default rbx-<name>-; aux profiles rbx-<profile>-; up to 0.23.0 gha-..., whose leftovers are still found). Used to find leftovers after restarts.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.Run.NamePrefix })
			}),
	}
}
