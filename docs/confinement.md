# What a runner can't do, per runtime

What each runtime blocks between a job and the host, and **who** blocks it.
A job is root in its runner (passwordless `sudo`), so everything below is
"root in the runner tries X". Keep this list in sync when confinement
changes (`internal/runtime/docker/docker.go`, `image/entrypoint.sh`,
`internal/runtime/host/{sys_linux.go,sandbox/}`) and when a probe measures
something new.

Status: **measured** = a live probe on bbb-invoices saw it refused (source
in brackets); **by construction** = follows from the setup, not probed;
**open** = not known yet.

Probes: `.github/workflows/probe-runtimes.yaml` (run by
`docs/spikes/runtime-runc-2026-11/probe.sh`; results
`results-three-runtimes-bbb-invoices-2026-11-12.txt`), the privilege-helper
attack harness in `docs/spikes/privsep-2026-11/`, the user-namespace
prototype in `docs/spikes/userns-2026-11/` (column "host + userns":
prototype and the `runner.sandbox.host.userns` implementation, live-measured
on bbb-invoices).

## Summary

| Attempt (as root in the runner) | `sysbox-runc` | `runc` | `host` | `host` + userns (GHA-026 phase 5) |
|---|---|---|---|---|
| Read the host disk (`mknod b 8 0` + read, or an existing `/dev/sd*`) | blocked, measured | blocked (open denied), measured | blocked (open denied), measured | blocked (`mknod` itself denied), measured |
| Mount the host disk | blocked (no node) | blocked (device cgroup refuses the open), by construction | blocked (`DevicePolicy=closed`), by construction | blocked, measured |
| Mount debugfs/tracefs (kernel internals) | blocked | **possible** (root with `SYS_ADMIN`, no AppArmor) | **possible** | blocked, measured |
| Load a kernel module (`modprobe`) | blocked, measured | blocked, measured | blocked, measured | blocked, measured |
| Write a kernel sysctl (`/proc/sys/kernel/*`) | **accepted**, open: does it reach the host? | blocked, measured | blocked, measured | blocked, measured |
| Trigger sysrq (`/proc/sysrq-trigger`) | blocked, measured | no effect (masked), measured | no effect (masked), measured | blocked, measured |
| Write host-wide `/sys` files | blocked, measured | blocked, measured | blocked, measured | blocked (files owned by unmapped host root), measured |
| Undo the protections (remount `/sys` or `/proc/sys` rw) | blocked | **possible** (root with `SYS_ADMIN`) | **possible** | blocked, measured |
| `rm -rf /`, `apt-get remove` | runner only, measured | runner only, measured | runner only (overlay upper), measured | runner only (overlay upper) |
| Reboot the host (`reboot(2)`) | ends only the runner (pid namespace), by construction | blocked (`SYS_BOOT` dropped), by construction | blocked (`SYS_BOOT` dropped), by construction | ends only the runner (pid namespace), by construction |
| Files written to shared host dirs | owned by the runner's mapped uid | owned by real root | owned by real root | owned by the mapped uid (300000+), measured |
| Deliberate escape (root with `SYS_ADMIN`) | **stopped** (user namespace) | **not stopped** | **not stopped** | **stopped** (user namespace) |

`runc` and `host` stop accidents, not attackers: with `SYS_ADMIN` and no user
namespace, a job that wants out has known ways out. That is why they are
behind `runner.allowedRuntimes`.

## `sysbox-runc`

- **User namespace** (Sysbox): the runner's root is an unprivileged uid on
  the host. This is what stops a deliberate escape.
- **Devices**: Docker's default device cgroup; no host block devices in
  `/dev`; `mknod` + read refused (measured).
- **Kernel modules**: refused (measured).
- **sysrq**: refused (measured).
- **Kernel sysctls**: the write to `/proc/sys/kernel/sysrq` was
  **accepted** (measured). Sysbox virtualizes parts of `/proc/sys`; whether
  this write is per-container or reaches the host is **open**.
- **`/sys`**: read-only (measured).

## `runc` (confined, rfc GHA-017)

Set in `internal/runtime/docker/docker.go` and the image's
`entrypoint.sh` `confine()`:

- **Capabilities**: all except `SYS_MODULE`, `SYS_RAWIO`, `SYS_BOOT`
  (dropped from the bounding set: no module loading, no raw I/O ports or
  `/dev/mem`, no `reboot`).
- **Devices**: Docker's default device cgroup, no `Devices` passed; a node
  made with `mknod` can't be opened (measured).
- **seccomp, AppArmor**: off (so dockerd and nested namespaces work).
- **`/proc`**: Docker's masks are lifted at create (dockerd needs
  `/proc/sys/net`), then `confine()` re-protects it before anything else
  runs:
  - `/proc/sys` read-only, except `/proc/sys/net` (this runner's network
    namespace);
  - `/proc/sysrq-trigger`, `/proc/kcore`, `/proc/keys`, `/proc/timer_list`,
    `/proc/latency_stats`, `/proc/sched_debug` covered with `/dev/null`;
  - `/proc/bus`, `/proc/fs`, `/proc/irq`, `/proc/acpi`, `/proc/scsi`
    read-only.
  - Root in the runner could undo these bind mounts (it has `SYS_ADMIN`):
    accident protection, not a boundary.
- **`/sys`**: read-only (measured).
- **cgroups**: delegated to the runner's own dockerd (nested limits work).

## `host` (rfc GHA-017; sandbox in `internal/runtime/host/sandbox`)

- **Namespaces**: own mount, pid, uts, ipc, cgroup namespaces; network
  namespace of a holder container. **No user namespace** (yet).
- **Capabilities**: `SYS_MODULE`, `SYS_RAWIO`, `SYS_BOOT` dropped from the
  bounding set (`sandbox/exec_linux.go`).
- **Devices**, two layers:
  - `/dev` is a fresh tmpfs holding only `null`, `zero`, `full`, `random`,
    `urandom`, `tty`, `net/tun`, its own `devpts` and `shm`;
  - the systemd unit has `DevicePolicy=closed` with exactly those allowed
    (`sys_linux.go`), so a node a job makes with `mknod` can't be opened
    (measured).
- **Kernel filesystems**: `proc`, `sysfs` (read-only), `cgroup2` mounted
  `nosuid,nodev,noexec`; `/proc` re-protected by the same `confine()` as
  `runc`.
- **`/tmp`, `/run`, `/dev/shm`**: tmpfs, `nosuid,nodev` (`/tmp` `noexec`
  with `runner.sandbox.tmpNoexec`).
- **Root filesystem**: a per-runner overlay of the image; `rm -rf /` only
  hits the overlay upper (measured).
- **With `user:`**: the daemon runs dropped; the root parent serves a
  closed command set over an inherited socket and builds every path itself
  (attack harness: every out-of-set request refused, measured).

## `host` + user namespace (rfc GHA-026 phase 5; `runner.sandbox.host.userns`, prototype + implementation live-measured)

Everything of `host`, plus:

- **User namespace**: the runner's root is uid 0 inside, mapped to an
  unprivileged host range (one of 64 ranges of 65536 from 1879048192,
  reserved in `/etc/subuid`; chosen by the root side, never by the daemon). Its capabilities
  count only for things its namespaces own: its own mounts, network, pids,
  cgroup subtree. This is what turns "accident protection" into a boundary.
- **Devices**: `mknod` of a real device fails at the syscall (needs
  `CAP_MKNOD` in the initial user namespace); a mount made inside is
  implicitly `nodev` for devices.
- **Kernel filesystems**: host-wide `/proc/sys`, `/sys` and `sysrq` files
  belong to host root, which is unmapped: writes refused even though `/sys`
  has to be mounted rw (nested privileged containers mount sysfs rw, and a
  user namespace can't mount it less restricted than it sees it). Only
  userns runners get a rw `/sys`; plain `host` runners keep it read-only.
- **Runner files**: the spec (with the runner's registration config) stays
  root's 0600 outside the runner's root; the runner gets it from its root
  parent over a pipe.
- **Mounts**: block filesystems (the host disk) and debugfs can't be
  mounted; `/sys` can't be remounted rw over a locked mount.
- **Image**: shared read-only via an ID-mapped mount (no chown, no copy);
  writes go to the runner's upper dir, owned by the mapped range on the host.
- **Still allowed**: dockerd, nested and privileged containers, nested
  cgroup limits, apt, bwrap, nested user namespaces (measured).

## Not blocked anywhere (by design)

- Network access within the profile's network and firewall.
- Nested Docker, including privileged nested containers (they sit inside
  the runner's confinement).
- Whatever is shared on purpose: `volumes.shared`, extra volumes, sticky
  state (`runner.sticky`).

## Changes

- 2026-11-13: list created (rfc GHA-026); entries taken from the GHA-017
  three-runtime probe and the GHA-026 privilege-helper harness; "host +
  userns" column from the phase 5 prototype.
- 2026-11-16: 0.17.1: plain `host` runners' `/sys` read-only again (0.17.0
  mounted it rw for every host runner); runner spec root-only again.
