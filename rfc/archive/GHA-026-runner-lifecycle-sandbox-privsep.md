---
id: GHA-026
title: Runner timeouts, sticky runners, a shared sandbox block, and a root helper over an inherited socket (privilege separation)
state: WIP
owner: "dit-darius"
priority: high
depends: [GHA-017]
created: 2026-11-12
found-in: GHA-017 review with the owner (2026-11-12) - host sandbox not configurable, `user:` excludes `runtime: host`, every runner ephemeral
---

# GHA-026 — Runner timeouts, sticky runners, sandbox block, privilege separation

## Context

GHA-017 shipped three runtimes (`sysbox-runc`, confined `runc`, `host`).
Review found four gaps:

1. **Timeouts are scattered and incomplete.** `runner.maxLifetime`,
   `runner.idleTimeout` and `runner.resources.maxWait` exist; nothing
   bounds "runner created -> job started" or "job started -> done", and
   removal has a fixed 30 s timeout.
2. **Every runner is ephemeral.** Persistent state exists only as
   `volumes:`. Jobs that want a warm toolchain, a filled Docker image store
   or build caches spread over the filesystem rebuild them every run.
3. **The `host` sandbox is not configurable.** Location
   (`/var/lib/gha-host-runners`), mount options (`/tmp`, `/run`,
   `/dev/shm`) and the starting user are fixed in code.
4. **`user:` excludes `runtime: host`.** With `user:` the daemon runs
   unprivileged after setup, but a host runner needs root at every start
   (overlay mount, systemd unit). And a job escaping a `runc`/`host` runner
   is root on the host (no user namespace; GHA-017 states it, GHA-024 was
   to address it).

## Goal

1. One `runner.timeouts` block covering a runner's whole life, the same for
   every runtime.
2. `runner.sticky`: a runner's complete state (root filesystem, its own
   Docker data) survives between jobs of the same key, for every runtime.
3. One `runner.sandbox` block for what all runtimes can honour, plus a
   `runner.sandbox.host` part for the jail-only settings.
4. Privilege separation without new surface: the root parent keeps root
   and serves a fixed set of operations to the unprivileged daemon over a
   socket pair it created before the fork. No socket file, no service, no
   extra user. `user:` then works with every runtime.
5. Containing an escape: a user namespace for `host` (and `runc` if
   Docker allows it), so root in the runner is not root on the host.

## Design

### 1. `runner.timeouts` (all runtimes)

```yaml
runner:
  timeouts:
    start: 5m       # runner created -> its job started (new). Covers a stuck
                    # registration, image pull or dockerd that never comes up.
    job: 6h         # job started -> done (new). The runner is removed; GitHub
                    # marks the job failed (runner lost).
    idle: 30m       # was runner.idleTimeout: never got a job
    lifetime: 6h    # was runner.maxLifetime: hard cap from creation
    stop: 30s       # removal: SIGTERM, then this long, then kill (was fixed 30s)
    admission: 0s   # was runner.resources.maxWait
```

- Ceilings (`boundCeiling`) per profile like today's; `0` = off where it
  is today.
- Old keys accepted for one release with a deprecation warning naming the
  new key (the mechanism of 0.6.0's `gateway:` rename), then errors.
- `dns.timeout`, `registryCache.upstreamTimeout` stay where they are: they
  belong to other services.
- Metric `gha_scaleset_runners_removed_total{reason}` gains
  `start_timeout`, `job_timeout`.

### 2. `runner.sticky` (all runtimes)

```yaml
runner:
  sticky:
    key: workflow        # none (default) | repo | workflow | job
    maxEntries: 20       # kept states per profile; least recently used evicted
    maxAge: 7d           # evicted when unused this long
    maxSizeMB: 0         # per state; 0 = unbounded (or the disk cap)
```

- **What is kept:** the runner's complete writable state. `host`: the
  overlay upper and the runner's Docker data dir. `runc`/`sysbox-runc`:
  the container's writable layer and its `/var/lib/docker` (Sysbox:
  `/var/lib/sysbox/docker/<id>`; runc: its volume), by **committing to a
  per-key image + keeping the Docker data dir** instead of removing them.
- **Where the job lands:** GitHub chooses the runner, not us, and a runner
  doesn't know its job until JobStarted. So a sticky profile starts
  runners **without** state, and at JobStarted the job's key selects the
  state:
  - `host`: an overlay can't be swapped under a running process tree, so
    the runner's sandbox is assembled at JobStarted: the runner process
    starts in a minimal stage-1 root, and at JobStarted the helper builds
    the root from the key's kept upper and the job continues there. Open
    point: whether this is feasible with the GitHub runner process already
    running; fallback: the same per-key binds as option A below.
  - containers: same constraint; option A: the runner's own dockerd data
    and work dir (the expensive state) are per-key bind mounts attached at
    JobStarted like per-job volumes, the container's root stays ephemeral.
    Option B: a sticky key per scale set (one scale set per workflow,
    labels route the job), so the state is known at start. Decide in the
    implementation; A covers most of the value (images, build cache).
- **One runner per key at a time:** a second job with a busy key gets a
  fresh, not-kept state (`sticky.concurrent: fresh`, default) or waits
  until the key is free (`wait`).
- **Reset:** `gha-scaleset sticky -profile p -key k -drop` (all keys:
  `-all`), and a state is never reused after its runner failed to start or
  was removed by a timeout.
- **Security:** state persists across jobs of the same key. Same caveat as
  `volumes.shared` (PROJECT.md invariant 12): trusted workloads; documented.
- Metrics: `gha_scaleset_sticky_states`, `..._bytes`, `..._hits_total`,
  `..._misses_total`, `..._evictions_total`.

### 3. `runner.sandbox` (common) and `runner.sandbox.host`

```yaml
runner:
  sandbox:                     # every runtime translates what it can
    tmp: {size: 4GiB, noexec: false}
    devShm: {size: 1GiB}
    readOnly: [/etc/ssl]       # extra read-only paths inside the runner
    host:                      # runtime host only
      dir: /var/lib/gha-host-runners   # root only (a profile can't point it elsewhere)
      run: {size: 512MiB}
```

- Containers: `tmp` -> `--tmpfs /tmp:size=..`, `devShm` -> `--shm-size`,
  `readOnly` -> read-only binds; `host`: the sandbox plan's mounts.
- Not configurable (the host protection): read-only `/sys`, kernel sysctls,
  no block devices.
- Capabilities: a runtime that can't honour a key rejects it at load
  (GHA-022 mechanism).

### 4. Privilege separation over an inherited socket pair

Today (`internal/privdrop.Exec`) the root parent drops its own bounding set
and sets `no_new_privs`, then starts the child as `user:` and only waits.

New:

- The root parent creates a `socketpair(AF_UNIX, SOCK_SEQPACKET)` and
  starts the child with one end as fd 3 (`ExtraFiles`). The parent keeps
  root and its capabilities; the **child** drops (bounding set,
  `no_new_privs`, then `user:`) before running any daemon code.
- No path, no listener, no unit, no user: the only way to the helper is
  the inherited descriptor. SEQPACKET keeps message boundaries; no peer
  check is needed since only the child holds the other end (`CLOEXEC` on
  it in the child, so nothing the daemon executes inherits it).
- **Closed command set**, each a fixed struct (JSON per message), no
  free-form paths or argv:
  - `host.prepare{runner}` / `host.cleanup{runner}`: dirs + overlay under
    `sandbox.host.dir`, paths built by the helper from a validated runner
    name (`^[a-z0-9-]{1,63}$`)
  - `host.start{runner, holderPid, slice, limits}` / `host.stop{runner}`:
    the systemd unit (argv fixed: this binary's helper mode + the spec it
    wrote itself)
  - (later, if wanted) per-job volume attach, disk images: today's
    capabilities for them could move here too, leaving the daemon with
    none.
- The helper never reads the config, never talks to GitHub or Docker, and
  validates every field (runner name pattern, slice must be one of the
  profile slices it created at setup, limits numeric).
- **Lifetimes:** child dies -> parent reads EOF -> parent exits (systemd
  restarts both, as today). Parent dies -> child gets `PDEATHSIG` and the
  socket closes -> exits.
- Result: `user:` works with `runtime: host`; the daemon process that
  talks to the network holds no root.
- Caveat stated in the docs: while the daemon is in the `docker` group,
  the Docker socket is root-equivalent anyway. Privilege separation pays
  off fully only with the Docker operations behind the helper too (out of
  scope; noted).

### 5. Containing an escape: user namespace (supersedes GHA-024's userns part)

- `host`: the sandbox helper creates a user namespace mapping root in the
  runner to an unprivileged subordinate uid range (`/etc/subuid` entry for
  a dedicated `gha-runners` user, 65536 ids per concurrent runner); the
  runner's dockerd runs rootless-compatible inside it (native overlay in
  userns, kernel >= 5.11; bbb-invoices: 6.8). Ubuntu's
  `kernel.apparmor_restrict_unprivileged_userns=1` needs an AppArmor
  profile for the helper allowing `userns` (installed by
  `deploy/install.sh`), not a global sysctl change.
- `runc`: Docker's per-container user namespaces (`--userns` modes,
  Docker 28+) if they allow the runner's own dockerd; otherwise `runc`
  stays "trusted only".
- Measure: dockerd, nested containers, bwrap (as root and as a normal user,
  GHA-017 §4), `apt-get`, builds, per-job volumes (ID-mapped, like Sysbox).
- Then, on top: seccomp allowlist and `NoNewPrivileges`/`ProtectKernel*`
  where compatible (GHA-024's remaining scope).

**Amendment (2026-11-13, prototype `tools/gha-scaleset/docs/spikes/userns-2026-11`).**
A Go prototype on bbb-invoices ran the 0.16.0 runner image as root in a
user namespace mapped to 300000-365535: dockerd, nested and privileged
containers, nested memory limits, apt, bwrap (runner and nested) work;
`mknod`, sysctls, sysrq, host-wide `/sys`, modules, mounting the host disk
or debugfs, remounting `/sys` rw are refused. What changes in the design:

- **No subuid entry, no `newuidmap`, no AppArmor profile.** The root
  parent creates the namespace and the kernel writes the maps
  (`SysProcAttr` Uid/GidMappings); `apparmor_restrict_unprivileged_userns`
  only restricts unprivileged creators. The ranges are still recorded in
  `/etc/subuid`/`/etc/subgid` (by `deploy/install.sh`) so other tools
  (Sysbox, rootless Docker) don't hand out the same ids.
- **No chown of the image**: the unpacked image is ID-mapped
  (`open_tree` + `mount_setattr(MOUNT_ATTR_IDMAP)`) to the runner's
  namespace and used as the overlay lower; the shell prototype's chown took
  572s. One unpacked image serves every range.
- Required details found: the child needs `Credential{0,0}` (else it runs
  as the overflow uid with no capabilities) and setgroups allowed (apt);
  `/sys` is mounted rw (nested privileged containers mount sysfs rw; a user
  namespace can't mount it less restricted than it sees it) - host-wide
  files stay unwritable because their owner, host root, is unmapped.
- Still to design in the implementation: one range per runner slot (owned
  upper/Docker dir/cgroup chowned to it, freed on removal; sticky state
  keeps its slot's ownership or is shifted with an ID-mapped mount),
  ID-mapped `volumes.*` binds (as `repovol_linux.go` does for Sysbox), and
  the helper path for `user:` (the root parent does the ID mapping).
- `runc` with `--userns`: not attempted; stays "trusted only".

**Amendment (2026-11-13, network):** joining the holder's network namespace
doesn't work with a user namespace: the holder's sysfs superblock is owned
by the initial user namespace (the runner can't mount sysfs), and the
runner has no NET_ADMIN over it (its dockerd's iptables fail with
"operation not permitted"). The runner gets its own network namespace
(`CLONE_NEWNET`, owned by its user namespace), and the helper moves the
holder's eth0 into it (the holder stays for IPAM, labels, inventory). The
runner configures the address from the holder's IP and the network's
gateway/prefix. Its resolv.conf uses the runner's DNS list directly
(the holder's 127.0.0.11 is unreachable there). proto2 verified this
end-to-end on bbb-invoices (dockerd, nested and privileged containers,
apt, bwrap work; mknod, sysctls, sysrq, host-wide `/sys`, host disk/debugfs
mounts are refused).

## Decision (2026-11-12): sticky = per-key scale sets (design B)

The owner chose B: GitHub reports the job only once the runner runs, so
the state can't be swapped under an already-booted runner. A sticky
profile is dedicated to one key (one repo or workflow, routed by its own
labels), so the key is known when the runner is created and the **whole**
state is restored and kept:

- `runner.sticky: {enabled: true, maxSizeMB, maxAge}` per profile; the key
  is the profile itself (its scale set); `maxRunners` of a sticky profile
  is 1 (one state, used by one runner at a time).
- containers: on removal the runner container is committed to a per-profile
  image (`gha-sticky/<profile>:latest`) instead of being thrown away; its
  `/var/lib/docker` (Sysbox: its own data dir; runc: a named volume
  `gha-sticky-<profile>-docker`) and work dir persist; the next runner
  starts from that image and those volumes. Measured on bbb-invoices:
  `docker commit` of a Sysbox container keeps installed packages and files;
  a named volume on /var/lib/docker under Sysbox keeps its data.
- host: the overlay upper of the profile is kept (`runners/<sticky key>/upper`)
  and reused as the next runner's upper.
- reset: `gha-scaleset sticky-reset -profile p`; also when a runner failed
  to start or hit a timeout (state may be broken), and when the runner
  image changes (the kept state was built on the old one).
- the registration and runner-local config are reset per run (JIT config
  is single-use; `.runner`, `.credentials` removed before reuse).

## Acceptance criteria

- [x] `runner.timeouts` (start, job, idle, lifetime, stop, admission) for
      every runtime; old keys deprecated with a named replacement; metrics
      reasons; live: a stuck start and an overlong job are removed on time.
- [x] `runner.sticky` with `key`, eviction limits, concurrency policy, reset;
      for `host` and the container runtimes; live: second run of a workflow
      finds the first run's installed packages and Docker images.
- [x] `runner.sandbox` common keys honoured or rejected per runtime;
      `runner.sandbox.host.dir` root only.
- [x] Root helper over the inherited socket pair, closed command set,
      fuzz/unit tests of the validator; `user:` + `runtime: host` works
      live; the unprivileged daemon has no capabilities beyond what the
      remaining non-helper operations need.
- [x] User namespace for `host` (and `runc` if possible); live: an escape
      attempt (e.g. writing `/proc/sysrq-trigger`, `nsenter -t 1`,
      mounting the host's root) from root in the runner fails; all GHA-017
      probe checks still pass. (`runner.sandbox.host.userns`; `runc` stays
      "trusted only". Live on bbb-invoices, root and `user:`:
      dockerd/nested/privileged/apt/bwrap work; mknod, sysctls, sysrq,
      host-wide `/sys`, host disk/debugfs mounts refused; cleanup unmounts
      the ID-mapped lower.)
- [x] Docs: README (Runtimes, Security model, Upgrading), `-h`, schema,
      examples, PROJECT.md invariants 3 and 7.

## Validation

Unit tests for config (deprecation, ceilings, capability rejections),
sticky key derivation and eviction, the helper's command validator.
Live on bbb-invoices with scratch scale sets (as in GHA-017):
`docs/spikes/runtime-runc-2026-11/probe.sh` extended per phase.

## Order

1 (timeouts) -> 4 (privilege separation) -> 3 (sandbox block) -> 2 (sticky)
-> 5 (user namespace). 4 before 5: the user namespace setup needs root at
runner start, which 4 provides with `user:`.

## Relation to other tickets

- GHA-024 (confinement): its user-namespace part moves here (§5); seccomp
  and `NoNewPrivileges` remain there.
- GHA-025 (host volumes/disk/IO): independent; per-job volumes on `host`
  become ID-mapped once §5 gives runners a user namespace.

## Completion
- Commit/PR: main (a67b9be, 6aeed3d, 385d528)
- Date: 2026-11-13
- Result: all five phases done and live on bbb-invoices (scratch, root and `user:`). Phase 5 (`runner.sandbox.host.userns`) deployed to prod on bbb-invoices as a dedicated `userns-host` profile (0.17.0-rc1): 4 real GitHub jobs ran on it and succeeded (dockerd, nested/privileged containers, bwrap, the arx fixture pattern; escape attempts refused).
- **Known limitation (found live):** `volumes.*` on a userns runner need ID-mapping (rfc GHA-025, not done): the shared cache dir (host uid 1001, mode 2770) is not writable by the mapped job uid, so the `userns-host` validation profile runs with `volumes.shared` disabled.

## Post-release review (0.17.1, 2026-11-16)

Review of the phase 5 implementation as released in 0.17.0 found, and
0.17.1 fixes:

- The runner spec (it carries the JIT registration config) was 0644 and
  the runner dirs 0755, readable by every host user, so the daemon side
  could hand the userns child its spec. Now 0600/0711 again; the userns
  child reads its spec from a pipe its root parent writes.
- `/sys` was mounted rw for every host runner, not only userns ones
  (`exec_linux.go` cleared the read-only flag unconditionally). The plan now
  makes it rw only with a user namespace; plain `host` keeps it read-only.
- The uid range was chosen by the (possibly dropped) daemon from
  `subuidEnd()` (moved whenever `/etc/subuid` changed) and recorded in the
  runner dir, not atomically. Now: a fixed block (64 x 65536 from
  0x70000000) reserved by `deploy/install.sh` as
  `gha-host-runners:1879048192:4194304` and checked by the preflight; the
  root side alone claims a range (flock + O_EXCL claim file, released on
  cleanup) and ignores any range the daemon sends.
- The network-metrics pid was read from a file in the runner's upper (job
  writable); now root's file in the runner dir, read over the helper.
- A config naming a runner image not yet pulled crash-looped the daemon
  (9 restarts on the 0.17.0 deploy); the preflight now pulls a missing
  image.
- The prod validation profile matched `runs-on: self-hosted`, so ordinary
  jobs (the 0.17.0 release build) landed on it: it now has only its own
  label.

