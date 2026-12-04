---
id: GHA-017
title: Selectable runner runtime (sysbox-runc | runc | host) with a runtime-independent pivot_root sandbox
state: DONE
owner: "dit-darius"
priority: medium
depends: [GHA-022]
created: 2026-11-11
found-in: payment tests (arx-nodes-monorepo, branch ci/gha-scaleset-runners) fail on gha-scaleset runners - bwrap can't mount /proc under Sysbox
---

# GHA-017 — Selectable runner runtime and host confinement

## Context

### The failing case (reproduced 2026-11-11 on bbb-invoices)

The payment integration tests (`tests.yaml`, job "Payment SQL, fork and Nexo
contracts"; `services/payment-service/tests/commerce/m1_nexo_composition.rs`,
`run_m1_nexo_composition.py`, `nexo-gateway/tests/support/subscription_gateway.rs`)
start nexo-service and nexo-gateway under bubblewrap so each gets a private
`/tmp`, a read-only `/` and its own pid namespace:

```
bwrap --die-with-parent --unshare-pid --ro-bind / / --tmpfs /tmp --proc /proc --dev /dev -- true
```

They run inside a fixture container that the job starts on the runner's
private dockerd (`--cap-add SYS_ADMIN`, seccomp and AppArmor unconfined).
Under Sysbox (CE 0.7.1, kernel 6.8) this fails:

```
bwrap: Can't mount proc on /newroot/proc: No such file or directory
mount("proc", "/newroot/proc", "proc", MS_NOSUID|MS_NODEV|MS_NOEXEC, NULL) = -1 ENOENT
sysbox-fs: Error during syscall mount processing ... (Error receiving first-child pid: EOF)
```

Isolated with a static reproducer (repeats bwrap's steps):

| new root | new pid ns | proc mount after pivot_root |
|---|---|---|
| bind of `/` | no / yes | OK |
| fresh tmpfs | no / yes | ENOENT |

i.e. Sysbox's mount interception fails for a procfs mount after
`pivot_root` into a fresh tmpfs, which bwrap always does. Same result
directly in the Sysbox container (no Docker-in-Docker). The same bwrap
command works in a plain runc container with `SYS_ADMIN` and seccomp/AppArmor
unconfined on the same host. Developers' machines (no Sysbox) are not
affected. Not fixable through gha-scaleset configuration today.

### Today

- `runner.runtime` exists (global, root only, default `sysbox-runc`) and
  accepts any runtime name registered in Docker; only Sysbox is tested.
- Containers are never privileged (`internal/runtime/docker.go` hostConfig).
- The runner image starts its own `dockerd`; that needs Sysbox, or
  `--privileged` without it.
- Per-job volumes (ID-mapped mounts into the runner's user namespace),
  `resmetrics` (`/var/lib/sysbox/docker`) and the preflight message
  ("install sysbox") assume Sysbox.
- GHA-022 (done, 2026-11-12) introduced the runtime backend interface
  (registry, `Capabilities`, `RunnerSpec`, `Handle`, optional abilities:
  `VolumeAttacher`, `FileReader`, `PidSource`, `Addresser`) with
  `sysbox-runc` as the only backend. This RFC adds the `runc` and `host` backends on it and fills
  their capability rows; GHA-003 adds the VM backends the same way.

## Goal

1. Workloads that Sysbox can't run (nested namespaces like bwrap, other
   mount-heavy tooling) can run on gha-scaleset runners without changing the
   workloads, on runners an admin explicitly designates for trusted jobs.
2. Such runners still protect the host from **accidents**: a CI job that runs
   `rm -rf --no-preserve-root /`, removes system packages, or writes to a
   raw disk must not damage the host. Deliberate escapes by a job with
   `SYS_ADMIN` are out of scope (trusted jobs only); that is stated, not
   hidden. The protection is one sandbox layer that works the same on every
   runtime.
3. Nobody gets a weaker runner by accident: the default stays `sysbox-runc`,
   weaker runtimes need an explicit root-level acknowledgement, and every
   feature a runtime can't provide is rejected at config load.

## Design

### 1. `runner.runtime` values

| Value | What the runner is | Job isolation from the host | Nested Docker | bwrap / nested namespaces |
|---|---|---|---|---|
| `sysbox-runc` (default) | container under Sysbox, unprivileged | user namespace + Sysbox, host kernel | yes, unprivileged | no (Sysbox bug above) |
| `runc` | container under runc, **privileged** | from accidents: the sandbox (§3); from a deliberate escape: none | yes | yes |
| `host` | the runner runs as a process tree on the host, no container | from accidents: the sandbox (§3); from a deliberate escape: only with a user namespace (§4) | yes (§4) | yes as root; as a normal user needs an AppArmor userns allowance on Ubuntu (§4) |

`runc` is always privileged: an unprivileged runc container can't start the
runner's dockerd, so that variant has no use. `runner.runtime` keeps its
name and meaning; the accepted values are the registered backends (GHA-022),
so other names are rejected and GHA-003 adds e.g. `kata` as a new backend.

### 2. The acknowledgement gate (root only)

`runc` and `host` let a job reach the host unless confined. To use them the
root config must say so explicitly:

```yaml
runner:
  runtime: sysbox-runc          # root default
  allowedRuntimes: [sysbox-runc, runc]   # root only; default [sysbox-runc]
aux:
  payments:
    labels: [self-hosted, trusted-nested]
    runner:
      runtime: runc             # allowed because the root lists it
```

- `runner.allowedRuntimes` (root only, default `[sysbox-runc]`) lists the
  runtimes any profile may use. A profile choosing a runtime not listed is a
  config error naming the key to change. This is the "I know these runners
  can reach the host" switch, kept in the one place only the host admin edits.
- `runner.runtime` becomes per profile (today root only), bounded by
  `allowedRuntimes`. This lets one host run normal Sysbox runners and a
  separate trusted scale set (own labels, own `runs-on`) side by side.
- Startup logs a WARN per profile not on `sysbox-runc`, and
  `gha_scaleset_runtime_info{profile,runtime,confinement}` is exported.

### 3. Sandbox layer (every runtime)

A sandbox step runs **inside whatever the runtime started, just before the
runner entrypoint**: a small static helper in the runner image
(`/usr/local/bin/gha-sandbox`, Go, no libc needed after the pivot) that sets
up the job's root and execs the entrypoint. Same code and same mount order on
every runtime, so the job sees the same filesystem semantics everywhere
(Liskov: each runtime is substitutable behind it).

```yaml
runner:
  sandbox:
    enabled: true        # default: true for runc and host, false for sysbox-runc (see below)
    devices: minimal     # minimal (null, zero, full, random, urandom, tty, pts) | host (refused unless allowedRuntimes ack)
```

Steps (verified with a prototype on bbb-invoices, 2026-11-11, see Evidence):

1. New mount, pid, uts and ipc namespaces; `/` made private.
2. **Root = overlay**: lower = the runner image root fs (read-only, shared by
   all runners using that image digest), upper + work = per-runner directory.
   On the runner's disk image when `runner.resources.max.diskMB` is set, so a
   job filling the disk fills only its own capped image.
3. Fresh kernel filesystems in the new root: `proc` (nosuid, nodev, noexec),
   `sysfs` **read-only**, tmpfs `/tmp` (1777), tmpfs `/dev` with only the
   minimal device nodes bind-mounted, `devpts` (newinstance).
4. **`volumes:` carried over unchanged**: every mount the runtime set up from
   `volumes:` (shared, extra, the per-job repo/workflow slots with `rslave`
   propagation) is bind-mounted at its `mountPath` in the new root with the
   same flags (`ro`, `noexec`, `nosuid`, `nodev`). `volumes:` stays the only
   place host paths are declared; the sandbox adds none.
5. `pivot_root` into the overlay, old root **detached** (`MNT_DETACH`) and its
   mount point removed, so no path leads back to the previous root.
6. Drop `CAP_MKNOD` and `CAP_SYS_MODULE`, `CAP_SYS_RAWIO`, `CAP_SYS_BOOT`
   from the bounding set (not needed by dockerd or bwrap); keep `SYS_ADMIN`
   (needed by both). Exec the entrypoint.

What protects what:

| Accident | Stopped by |
|---|---|
| `rm -rf --no-preserve-root /`, `apt-get remove`, `yum remove python`, overwriting `/usr` | **copy-on-write**: writes and deletes land in the per-runner upper layer (deletes as overlay whiteouts); lower layer and host untouched; thrown away with the runner |
| `dd of=/dev/sda`, `mkfs`, mounting a host disk | **no device**: the sandbox `/dev` has no block devices, `CAP_MKNOD` is dropped so none can be created, and the runtime's device cgroup denies block devices. CoW does *not* help here (a device write goes to the disk) |
| writing to `/sys` (disk, driver, kernel settings) | `sysfs` read-only |
| loading kernel modules, raw port I/O, reboot | dropped capabilities |
| filling the host disk | upper layer on the runner's disk image (`max.diskMB`) |
| writing into persistent volumes | **not stopped by design**: writable `volumes:` are the place jobs keep data across runs; set `mode: r` (or `rx`) to protect one |

Not stopped (documented): a job deliberately using `SYS_ADMIN` to escape
(e.g. re-mounting, `nsenter` into host namespaces through a still-reachable
`/proc` of a privileged container). Only a user namespace closes that (§4
for `host`; not available with privileged `runc`).

Per runtime:

| | `sysbox-runc` | `runc` (privileged) | `host` |
|---|---|---|---|
| Sandbox default | off (Sysbox already isolates; see caveat) | **on** | **on** (it is the runtime's confinement) |
| Lower layer | the container's image | the container's image | the runner image unpacked once per digest |
| Upper layer | per-runner dir inside the container | per-runner dir inside the container | per-runner dir or disk image on the host |
| Device protection | Sysbox already | the sandbox `/dev` + device cgroup (a privileged container otherwise sees every host device) | the sandbox `/dev` + device cgroup of the runner's scope |

Caveat for Sysbox: its mount interception fails for a `proc` mount after
`pivot_root` into a **fresh tmpfs** (Context). The sandbox pivots into an
overlay, not a tmpfs; whether that triggers the same bug is the first thing
to test. If it does, `sandbox.enabled` stays off and is refused for
`sysbox-runc` until Sysbox is fixed.

Further hardening on top of the sandbox (`runner.confinement`, opt-in, per
profile, root sets the minimum): `seccomp` profile, `noNewPrivileges`, user
namespace where the runtime allows it (§4).

### 4. The `host` runtime

The runner is a process tree on the host, started by the daemon:

- **Root fs:** the configured runner image is unpacked once per image digest
  (`docker create` + export into `/var/lib/gha-scaleset/rootfs/<digest>`,
  read-only) and used as the sandbox's lower layer (§3). So the job
  environment equals the container runtimes' (same tools, same entrypoint).
- **Start:** the daemon creates the runner's network namespace (veth on
  `gha-ci`) and cgroup scope, then runs the same sandbox helper (§3) with
  `+net` (+ user if enabled), which execs the entrypoint as uid 1001.
  Implemented in Go (`internal/runtime/host`), a second `runtime.Backend`
  (Lifecycle, Inventory, optional abilities);
  `Pid`/`Wait`/`List` map to the process tree, owner keys are kept in a
  state file instead of container labels.
- **Nested Docker:** the entrypoint's dockerd runs inside the runner's
  namespaces. With a user namespace it must be rootless-capable (dockerd in
  userns, fuse-overlayfs or native overlay in userns on kernel ≥ 5.11); the
  image's entrypoint gets a mode for that. Without userns it runs as real
  root in its own mount/net namespaces (no stronger than `runc`).
- **Unprivileged user namespaces on the host:** bbb-invoices (Ubuntu,
  kernel 6.8) has `kernel.apparmor_restrict_unprivileged_userns = 1`.
  Unprivileged processes inside the runner (bwrap!) need an AppArmor profile
  allowing `userns`, or the restriction lifted for the runner's profile.
  The daemon installs a dedicated AppArmor profile for host runners (allow
  `userns`, deny the rest of the host) instead of changing the sysctl
  globally. Verified 2026-11-11: inside the prototype sandbox, bwrap as root
  works; bwrap as an unprivileged user fails (`setting up uid map:
  Permission denied`; kernel: `apparmor="DENIED" profile="unprivileged_userns"
  capname="setpcap"/"net_admin"`). The arx payment fixtures run as root, so
  they are not affected; jobs running bwrap as a normal user need the
  profile.
- **Per-job volumes:** attached with the same ID-mapped mount code (the
  runner has a real host pid and userns), so likely supported; to verify.
- **Cleanup:** kill the scope, unmount the overlay and staging mounts,
  remove the upper dir and the disk image; leftovers adopted/removed at
  start like containers.

### 5. Capabilities per runtime (rejected at load, never at job time)

| Feature | sysbox-runc | runc | host |
|---|---|---|---|
| Nested Docker | yes | yes | yes (rootless with userns) |
| bwrap-style nested namespaces | no | yes | yes (with AppArmor userns allowance) |
| Per-job volumes (repo/workflow) | yes | **no** (no userns to map into; rejected) | to verify, expected yes |
| Shared/extra volumes, noexec staging | yes | yes | yes |
| Disk cap (`max.diskMB`) | yes | yes | yes |
| Floors/limits (GHA-011) | yes | yes | yes (scope under the slice) |
| Per-runner metrics | yes | yes (fix: Docker data path for non-Sysbox) | yes (scope cgroup + own netns) |
| Registry cache | yes | yes | yes |
| Sandbox (CoW root, minimal /dev, read-only /sys) | off by default (to test, see §3 caveat) | on | on |

The table lives in code as each backend's `Capabilities()` (GHA-022), so
config load rejects unsupported features and adding Kata later is one
backend with its own row.

### 6. Config, docs, metrics

- Option table: `runner.runtime` (per profile, enum), `runner.allowedRuntimes`
  (root), `runner.sandbox.*` and `runner.confinement.*` (per profile, root
  minimum for booleans: a profile may only turn them up). Schema, flags/env, examples
  (99-advanced; a new `14-trusted-nested-runner.yaml` with a Sysbox root and
  a confined `runc` profile for bwrap jobs), README "Runtimes" section with
  the tables above and the threat statement, PROJECT.md invariants updated
  (invariant 3 becomes "runners are isolated per their runtime; weaker
  runtimes need `allowedRuntimes`").
- Preflight: runtime-aware messages; `host` checks overlay, userns,
  AppArmor; `-check` reports the effective confinement per profile.

## Evidence (bbb-invoices, 2026-11-11)

Prototype sandbox on the host (no Sysbox, no user namespace): new
mount/pid/uts/ipc namespaces, overlay root (lower: read-only Debian bookworm
root fs with bubblewrap 0.8.0, upper: per-run dir), fresh `/proc`, read-only
`/sys`, tmpfs `/tmp`, minimal `/dev`, `pivot_root`, old root detached.

| Inside the sandbox | Result |
|---|---|
| `bwrap --die-with-parent --unshare-pid --ro-bind / / --tmpfs /tmp --proc /proc --dev /dev -- true` | works |
| `/tmp` private inside bwrap | yes (empty) |
| own pid namespace inside bwrap | yes (4 processes visible) |
| `bwrap --unshare-all --unshare-user --uid 1000 ...` (store-review) | works |
| bwrap as an unprivileged user | fails: AppArmor `unprivileged_userns` (see §4) |
| `apt-get remove perl-base` | removed inside the sandbox only |
| `rm -rf --no-preserve-root /` | sandbox emptied; host `/` unchanged (29 entries before and after), lower layer intact (17 whiteouts in the upper layer) |

Host services (gha-scaleset, sysbox-fs, docker) active throughout; all test
files and mounts removed afterwards.

## Findings during implementation (2026-11-12, bbb-invoices)

Phase A (4dcc3df, live: `docs/spikes/runtime-runc-2026-11/`): a privileged
`runc` runner runs nested Docker and the bwrap command from Context; the
same job on `sysbox-runc` still fails (`Can't mount proc on /newroot/proc`).
But the privileged runner sees **14 host block devices** and reads `/dev/sda`
as root (`mknod` + read works too): exactly the `dd of=/dev/sda` accident.

Measured alternatives (same image, same host):

| `runc` container | nested `docker run` | bwrap in fixture | portmap, `-m/--cpus`, build | host block devices | `/sys`, `/proc/sys/kernel` | `/proc/sysrq-trigger` |
|---|---|---|---|---|---|---|
| `--privileged` | ok | ok | ok | **visible, readable** | writable | reachable |
| `--cap-add ALL` minus `SYS_MODULE`, `SYS_RAWIO`, `SYS_BOOT`; seccomp, AppArmor, systempaths unconfined; default device cgroup | ok | ok | ok (after cgroup delegation, below) | **none** (`mknod`+read denied by the device cgroup) | read-only | masked (re-protected) |

The second ("confined") needs two steps inside the runner before dockerd,
which the image's entrypoint does when told (`GHA_RUNNER_CONFINED=1`):
cgroup v2 delegation (remount `/sys/fs/cgroup` rw, move its processes into
a leaf `init` cgroup, enable all controllers in `subtree_control`), and
re-protecting `/proc` (`/proc/sys` read-only except this netns'
`/proc/sys/net`; `sysrq-trigger`, `kcore`, `keys`, `timer_list` masked;
`/proc/{bus,fs,irq,acpi,scsi}` read-only), because `systempaths=unconfined`
lifts Docker's masks to let dockerd write `/proc/sys/net`.

Decision: **`runc` runs confined** (no host devices, read-only `/sys`, no
module loading, raw I/O or reboot), not privileged. That covers §3's device,
`/sys` and capability rows at the container level, with Docker's own
mechanisms; the sandbox helper remains for the copy-on-write root (and for
`host`). The image declares it via the label
`io.bbb.gha-scaleset.runtimes` (e.g. `sysbox-runc,runc`); preflight rejects
`runtime: runc` with an image that doesn't list it.

### `host` prototype (2026-11-12, `docs/spikes/runtime-host-2026-11/prototype.sh`)

Shell prototype of the primitives the `host` backend implements, run as
root on bbb-invoices with the runner image (prod untouched; host `/` and
the cgroup tree identical before and after):

| Step | Result / lesson |
|---|---|
| rootfs: `docker create` + `export` of the runner image | 60–100 s, 1.7 GB: once per image digest, cached |
| overlay root (lower = rootfs, upper/work per runner) | ok; nested `/var/lib/docker` must be a separate dir (overlay on overlay: `invalid argument`) |
| netns + veth on `gha-ci`, IP from the bridge subnet, `resolv.conf` → gateway (forwarder) | nested `docker run` reaches the internet |
| `systemd-run --scope --slice <profile slice> -p DevicePolicy=closed -p DeviceAllow=…` | systemd's device eBPF filter: `mknod` + read of `/dev/sda` denied |
| new mount/pid/uts/ipc **+ cgroup** namespaces, `pivot_root`, old root detached | without the cgroup ns, the runner's dockerd wrote `/sys/fs/cgroup/{init,docker}` in the **host's** root cgroup and escaped the device filter (removed by hand); with it, the scope is the runner's cgroup root |
| bounding set minus `SYS_MODULE`, `SYS_RAWIO`, `SYS_BOOT` (not `MKNOD`: nested runc needs it; the device cgroup covers it) | dockerd, nested containers, bwrap in a fixture all ok |
| `rm -rf --no-preserve-root /`, `apt-get remove perl-base` inside | lower intact, 42 whiteouts in the upper, host unchanged |

Never create paths on the host's `/`: the prototype's first version did
(`/newroot`), so the helper only creates under the runner's own dirs.

## Resolution (2026-11-12)

What shipped differs from §3 in one deliberate way: there is **no separate
`gha-sandbox` helper in the runner image and no `runner.sandbox` switch**.

- `runc` is protected at the container level by Docker's own mechanisms
  (confined variant, see Findings): no host block devices (device cgroup),
  read-only `/sys` and kernel sysctls (the image's entrypoint re-protects
  `/proc`), no module/raw-I/O/reboot capabilities. The copy-on-write root
  §3 wanted already exists: it is the container's own writable layer
  (`rm -rf /` and `apt-get remove` inside a runc runner hit only that layer;
  verified live, the image and the host unchanged). A second overlay inside
  the container would add nothing but a nested-overlay storage problem.
- `host` gets exactly §3's sandbox, as code in this binary
  (`internal/runtime/host/sandbox`: a pure, unit-tested mount plan executed
  by the helper mode `gha-scaleset host-runner-sandbox`), plus systemd's
  `DevicePolicy=closed` instead of dropping `CAP_MKNOD` (nested runc needs
  mknod; the device filter makes any created block node unusable — verified).
- Sysbox: the same sandbox runs fine inside a sysbox-runc container (the
  proc-mount bug needs a *fresh tmpfs* pivot target; an overlay is fine), but
  Sysbox already isolates, so nothing is enabled there.
- `max.diskMB` (upper on the disk image) and IO limits are not offered for
  `host` yet; config rejects them with the key (capability table).

Moved out (GHA-024 confinement, GHA-025 host volumes/disk/IO + the arx job; not needed for the goal "bwrap jobs run, the
host is protected from accidents"):
- `runner.confinement` (seccomp profile, `noNewPrivileges`, user namespace
  for `host`): no workload needs it now; it is hardening against deliberate
  escapes, which this RFC states are out of scope for `runc`/`host`.
- per-job volumes on `host` (needs an ID-mapped mount without a user
  namespace: a plain bind into the runner's slot would do; to verify).
- The arx payment job on a trusted profile: needs that repository's CI
  pointed at a trusted label; the bwrap command it fails on passes on `runc`
  and `host` (live, `docs/spikes/runtime-runc-2026-11/`).
- Sysbox issue: filed as https://github.com/nestybox/sysbox/issues/1058
  (reproducer in `docs/spikes/sysbox-proc-mount-2026-11/`).

## Acceptance criteria

- [x] `runner.runtime` enum (`sysbox-runc` default, `runc`, `host`), per
      profile, bounded by root `runner.allowedRuntimes` (default
      `[sysbox-runc]`); other names rejected.
- [x] Capability table in code; unsupported features per runtime rejected at
      config load with the key to change.
- [x] `runc`: confined ("nearly privileged") mode (see Findings); Docker data
      path in resource metrics; preflight message.
- [x] `host`: second `runtime.Backend` implementation (rootfs from image,
      overlay per runner, namespaces + pivot_root, cgroup scope, veth on
      `gha-ci`, cleanup and adoption).
- [x] (amended, see Resolution) Sandbox for `host` in this binary; `runc` confined by Docker instead: overlay root
      (CoW), `volumes:` carried over with their flags, minimal `/dev`,
      read-only `/sys`, fresh `/proc`, tmpfs `/tmp`, old root detached,
      capabilities dropped as in §3.
- [x] (`rm -rf /` and nested accidents per runtime, block devices, mknod, /sys, kmod, sysctl; disk filling: `host` has no disk cap yet, rejected at load) Live accident tests per runtime with the sandbox on: `rm -rf
      --no-preserve-root /`, removing a system package, `dd of=/dev/sda`
      (no device), `mknod` (refused), writing `/sys` (read-only), filling the
      disk (capped); host and lower layer unchanged afterwards.
- [x] Sysbox + sandbox tested (overlay pivot vs the proc-mount bug);
      default and refusal decided from the result.
- [ ] (moved out, see Resolution) `runner.confinement` (seccomp, noNewPrivileges, userns where allowed)
      for all runtimes; documented what it adds over the sandbox.
- [x] (bwrap command: yes, live; arx job: moved out) The bwrap command from Context passes on `runc` and on `host` runners,
      and the arx payment job passes on a trusted profile without changes to
      the tests.
- [x] Sysbox profiles unchanged (no config change needed, same behaviour).
- [x] Config/schema/flags/env/examples/README/PROJECT.md; tests within the
      size caps and coverage floors; live checks under `docs/spikes/`.
- [x] Upstream: Sysbox issue filed with the static reproducer (nestybox/sysbox#1058).

## Validation

- Unit: config enum/gate/capability rejections; host runtime with fakes for
  namespaces/mounts (the syscalls behind a port, like `privdrop`).
- Live (scratch scale sets on bbb-invoices, prod untouched): bwrap matrix
  from Context per runtime; escape attempts per confinement switch;
  per-job volumes on `host`; metrics; cleanup after kill -9 of the daemon.

## Open points

- `runc` + user namespace: Docker forbids privileged with userns-remap; an
  alternative is per-container userns via Docker 28+ `--userns` modes if they
  allow what dockerd-in-runner needs. Verify; if it works, `runc` gains the
  missing boundary.
- `host` rootless dockerd: storage driver and cgroup v2 delegation inside a
  user namespace; measure build performance vs Sysbox.
- Whether `host` without user namespaces should be allowed at all, or only
  with `confinement.userns: true`. (Current view: allowed, since the goal is
  accident protection and the sandbox provides it; userns is extra.)
- Sysbox + sandbox: does the overlay pivot avoid the proc-mount bug?
- Upper layer size and placement when `max.diskMB` is not set: under
  `/var/lib/gha-scaleset/runners/<name>`, removed with the runner; a cap
  without a disk image would need quota (xfs/ext4 project quota) - decide.
- Effort estimate: `runc` + gate + confinement for runc ≈ 3–4 days; `host`
  ≈ 1.5–2 weeks (rootfs, namespaces, cgroups, net, cleanup, rootless
  dockerd, AppArmor), plus live verification.

## Completion
- Commit/PR: 4dcc3df (runc, gate), 195b740/297f86d (runc confined), b6bdfd6,
  bf2e359 (inventory scope, runtime label), host backend from the commit
  "host runtime backend (rfc GHA-017 phase C)" through "host runtime
  live-verified", the sandbox/Sysbox and docs commits after it (git log
  --grep GHA-017).
- Date: 2026-11-12
- Notes: live on bbb-invoices with scratch scale sets, prod untouched
  (`docs/spikes/runtime-runc-2026-11/`, `runtime-host-2026-11/`,
  `sysbox-proc-mount-2026-11/`). Runner image changes (confine step,
  runtimes label `sysbox-runc,runc,host`) reach prod with the next release;
  until then runc/host are refused by preflight with the 0.15.1 image.
  Follow-ups listed under Resolution.
