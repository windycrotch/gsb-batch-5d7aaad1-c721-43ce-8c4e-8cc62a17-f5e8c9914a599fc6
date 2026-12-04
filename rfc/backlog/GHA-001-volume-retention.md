---
id: GHA-001
title: Expire data in runner volumes (retention ttl/tti) via attach tracking and a FUSE proxy
state: TODO
owner: ""
priority: low
depends: []
created: 2026-10-30
found-in: design discussion while adding shared/repo/workflow/extra volumes to tools/gha-scaleset; redesigned 2026-10-30 around a FUSE proxy
---

# GHA-001 — Retention for runner volumes

## Context

`tools/gha-scaleset` mounts persistent host directories into runner containers
(`volumes.shared`, `volumes.repo` → `<hostPath>/<owner>/<repo>`,
`volumes.workflow` → `<hostPath>/<owner>/<repo>/<workflow>`, plus arbitrary
extra volumes). Nothing ever removes data from them: caches grow without bound,
and directories of repositories or workflows that no longer exist stay forever.
Today the README only suggests a host cron job
(`find /srv/gha -xdev -path '*/.slots' -prune -o -type f -atime +14 -print -delete`),
which every operator must remember, which knows nothing about what is in use,
and which deletes host files and runner files alike.

Reproduce: configure `volumes.repo.hostPath`, run jobs of repo A, delete repo A
on GitHub; `<hostPath>/<owner>/a` stays on disk indefinitely.

### The core problem: knowing what is safe to delete

Retention must never delete data that runners did not create. Nothing on disk
records which container wrote a file:

| Mechanism | Problem |
|---|---|
| fanotify mount marks | watch one mount; every runner's bind (and ID-mapped attach) is a *different* mount created at runtime; no create/delete events on mount marks |
| fanotify filesystem marks | create/delete events, but for the **whole filesystem**; on bbb-invoices that is `/` (Postgres, docker layers, everything) |
| inotify | one watch per directory, misses short-lived files, does not scale to large trees, lost on daemon restart |
| file owner | ID-mapped mounts write job-root files as host root: indistinguishable from host files |
| scanning for "new" files | needs a baseline; a host file deleted and recreated looks new; unacceptable blast radius on extra volumes |

So the tool has to **see the writes itself**: either because it creates the
directory per job (repo/workflow), or because writes go through it (FUSE proxy).

## Goal

Per-volume, opt-in expiry that can only ever delete objects the tool observed
being created by runners, with the performance cost paid only by volumes that
enable retention, and documented loudly.

## Scope

In:
- `retention` on `repo` and `workflow` (attach tracking, no proxy).
- `retention` on `shared` and extra **directory** volumes via a FUSE proxy.
- State DB, sweep, dry run, metrics, README section on FUSE costs.

Out:
- Size-based eviction (quota / LRU to a byte limit): separate ticket. The proxy
  makes it possible later.
- Per-job attribution as a user-facing feature (audit log, per-job quotas): the
  proxy could provide it; separate ticket if wanted.
- macOS hosts (no host kernel to mount FUSE into the runner VM; see §9).

## Design notes

### 1. Two mechanisms, chosen by volume kind

| Volume | Mechanism | Unit expired | Clocks | Cost |
|---|---|---|---|---|
| `repo` | attach tracking in the daemon (it creates and attaches `<owner>/<repo>` per job) | the whole `<owner>/<repo>` dir | first/last attach (DB) | none, native mounts |
| `workflow` | same | the whole `<owner>/<repo>/<workflow>` dir | first/last attach (DB) | none |
| `shared`, extra dir volumes | **FUSE proxy**: every writable runner mount of the volume goes through it | top-level entry (default) or file | creation / last access seen by the proxy | user-space I/O (see §7) |

Without `retention`, every volume is mounted directly exactly as today. Nothing
changes for users who don't opt in.

### 2. Retention is a property of the host path

Two profiles (or a predefined and an extra volume) can point at the same
`hostPath`. Rules, checked at config load across **all** profiles:

- Volumes are grouped by cleaned, symlink-resolved `hostPath`.
- If any volume in a group sets `retention`, **every writable mount** of that
  path in every profile goes through the proxy by default, including profiles
  that don't mention retention. Otherwise their writes would bypass tracking
  and never expire. Profiles affected this way get a startup warning naming
  the profile that enabled it. Exception: explicit opt-out per profile, §3.
- Different non-empty `retention` values in one group: config error naming
  both profiles.
- A path with retention must not overlap (parent/child) any other volume's
  path in any profile: config error.
- Retention is rejected on `unsafe` volumes and on non-directory host paths.

Retention is scoped and measured **per volume (host path)**, not per container:
one clock per object, shared by all mounts. An expired object is deleted once
and is gone from every mount at the same moment.

### 3. Direct vs proxied mounts (fill and read profiles)

The proxy is slow for small files (§10), so as few mounts as possible should
use it. The decision is made **once per (profile, volume) at config load**:
shared and extra volumes are mounted when the runner container is created,
before any job is known, so the granularity is the profile (= scale set =
`runs-on` label), not the individual job. Workflows pick fill or read
behaviour by choosing the runner label.

Key observation: every mount, direct or proxied, belongs to a runner. The
safety boundary of retention is "runner data vs host data", and a direct
runner mount doesn't cross it. What a direct mount loses is **tracking**:

| Clock | What the proxy must see | Direct read-only mount | Direct writable mount |
|---|---|---|---|
| `ttl` (age) | creations only | harmless: creates nothing | its creations are untracked → **never expire** (leak, not danger) |
| `tti` (idle) | creations **and every use** | its reads are invisible → objects it uses can expire under it | same, plus untracked creations |

Rules:

| Group has (any profile) | Profile's mount | Mounted |
|---|---|---|
| no `retention` | any | direct (today's behaviour) |
| `ttl` only | read-only (`mode` without `w`) | **direct**, info log |
| `ttl` only | writable, profile sets the group's retention or inherits it | **proxy** |
| `ttl` only | writable, profile sets `retention: ~` | **direct**, startup warning: "objects created by profile X on <path> are never expired" |
| `tti` (with or without `ttl`) | read-only | **config error**: its reads would be invisible to `tti`; make it writable-through-proxy or drop `tti` |
| `tti` | writable, `retention: ~` | **config error**, same reason |
| `tti` | writable, otherwise | **proxy** |

So the intended pattern, with `ttl` only:

```yaml
volumes:
  npm: {hostPath: /srv/gha/npm, mountPath: /mnt/npm}   # root: no retention

aux:
  npm-fill:                      # runs-on: npm-fill  -> FUSE, tracked, expires after 14d
    name: npm-fill
    volumes:
      npm: {mode: rwx, retention: {ttl: 14d}}
  npm-read:                      # runs-on: npm-read  -> direct, native speed
    name: npm-read
    volumes:
      npm: {mode: rx}            # read-only: nothing to track
```

Preferred reader setup is **read-only** (`mode: rx`): direct, native speed,
and tracking stays complete. `retention: ~` on a writable profile is for the
rare case where readers must also write (e.g. tools that update lock files in
place) and the operator accepts that what they create never expires.

Consistency between direct and proxied mounts of the same path:
- Proxied writes go to the backing directory, so direct readers see them
  immediately (same backing page cache).
- If **any** direct writable mount exists in the group, the proxy must not use
  `FOPEN_KEEP_CACHE` and keeps short attr/entry timeouts for that path,
  otherwise proxied readers could see stale data written directly. With only
  direct *readers*, keep-cache stays on (§7).
- Deletion by the sweep is visible to direct mounts at once (it happens in the
  backing dir); proxied mounts get explicit invalidations.
- An object created by a proxied writer and later deleted and recreated by a
  direct writer keeps its proxy record and expires on the original clock.
  Still runner data, so acceptable; documented.

A half-written cache read by a reader while a fill job writes is not new
(same as today) and is out of scope.

### 4. Config

```yaml
volumes:
  shared:   {hostPath: /srv/gha/shared,    retention: {ttl: 14d, tti: 3d}}
  repo:     {hostPath: /srv/gha/repos,     retention: {tti: 30d}}
  workflow: {hostPath: /srv/gha/workflows, retention: {tti: 7d, ttl: 90d}}
  npm:      {hostPath: /srv/gha/npm, mountPath: /mnt/npm, mode: rwx,
             retention: {tti: 14d, unit: entry}}

state:
  dir: /var/lib/gha-scaleset          # root only; daemon.db, volproxy.db
retention:
  interval: 5m                        # root only; sweep period
  dryRun: false                       # root only; log + count, delete nothing
  proxyDir: /run/gha-scaleset/fuse    # root only; where proxy mounts live
```

- `ttl`: age since the object was created. `tti`: time since last use.
  Go durations plus `d`. Empty/absent/`0` = keep forever. Both set: whichever
  expires first.
- `unit` (FUSE volumes only): `entry` (default) or `file`.
- Profiles inherit and override `volumes.<name>.retention.*` like any volume
  field, subject to §2. `state.*` and `retention.*` are global.
- First enable of retention on a path forces `dryRun` for one full sweep and
  logs the would-be set, unless `retention.dryRun: false` is set explicitly.
- Schema, flags/env, `-h`, examples and `99-advanced.yaml` updated (existing
  tests enforce coverage).

### 5. What the FUSE proxy tracks and expires

- **Only objects created through the proxy are eligible.** Content that
  existed before the proxy first served the path, or that was written
  directly on the host, is never expired. This holds for extra volumes on
  shared host directories too, which is what makes extra volumes safe.
- **Unit `entry` (default):** each top-level entry of the volume (file or
  directory) is one object. Its last use is the latest create/write/read/
  readdir/open of anything inside it. Caches are directory-shaped (a Go module
  dir, an npm package, a layer); deleting single files from inside them
  corrupts them. An entry is eligible only if the proxy created it.
- **Unit `file`:** each regular file/symlink is an object; empty directories
  the proxy created are pruned after their contents.
- **Open objects are never deleted.** The proxy knows which files are open
  through it; an expired object with open files (or a running process with its
  cwd inside, if detectable) is skipped and retried next sweep.
- **Deletion is visible everywhere immediately.** One FUSE mount per volume on
  the host, bind-mounted into every runner; the sweep deletes in the backing
  dir and sends kernel invalidations (entry/inode notify) so no mount keeps a
  cached dentry.
- Access times come from the proxy, not the filesystem, so `relatime` on the
  backing filesystem doesn't matter. Last-use writes to the DB are batched
  (e.g. at most once per object per minute) to keep the DB off the hot path.

### 6. The proxy process

- One long-lived companion service, `gha-scaleset-volproxy.service`
  (`gha-scaleset volproxy -config ...`, same binary, same config), serving one
  FUSE mount per retention path under `retention.proxyDir`.
- **Separate from the daemon on purpose:** if the proxy dies, every runner
  writing to that volume gets I/O errors (`ENOTCONN`) until its job ends. A
  daemon restart or upgrade must not touch it. The proxy restarts only on
  its own upgrade, which should be done when no runner has a writable proxied
  mount (the daemon can drain: stop starting runners, wait, then restart).
  Optional later: keep the FUSE fd in systemd's fd store to survive restarts.
- The daemon checks before starting each runner that the proxied mount is
  live (a `stat` on the mount; `ENOTCONN` = dead). If it isn't, it doesn't start
  runners of that profile and reports it in `/readyz` and metrics.
- Mount options on the FUSE mount: `allow_other`, `nosuid`, `nodev`, plus
  `noexec` when the volume mode lacks `x`; replaces host staging for these
  volumes.
- Library: `hanwen/go-fuse` v2 (pure Go; keeps `CGO_ENABLED=0`). Verify.
- SIGHUP reloads the config: new retention paths are mounted; removed ones are
  unmounted only when no runner uses them.

### 7. Performance and the documentation it requires

Every operation on a proxied volume crosses into user space and back. Expect
it to be noticeably slower than a direct mount, most of all for many small
files (`node_modules`, Go module cache, unpacking archives) and metadata-heavy
work (`stat`, `readdir`). FUSE passthrough (kernel handles plain read/write) is
in newer kernels (6.9+ as far as known at writing; verify); bbb-invoices runs
6.8, so no passthrough there.

The README gets a "Retention and FUSE" section stating plainly:
- retention on `shared`/extra volumes routes writable mounts through a
  user-space proxy and slows them down; give numbers from the benchmark (§10);
- a proxy crash fails every running job that writes to that volume;
- read-only mounts stay direct; writable mounts can opt out with
  `retention: ~` (their creations then never expire); `tti` is refused when
  any mount of the path is direct (§3);
- link the benchmark doc and state that numbers depend heavily on the host;
- `repo`/`workflow` retention has no performance cost;
- only objects created through the proxy are ever expired.
`-h` and the startup warning repeat the short version.

### 8. State and sweep

- SQLite via `modernc.org/sqlite` (pure Go). Two files in `state.dir`:
  `daemon.db` (repo/workflow attach history, written by the daemon) and
  `volproxy.db` (proxied objects, written by the proxy). One writer each.
  systemd units get `StateDirectory=gha-scaleset`.
- Losing a DB only resets clocks and forgets proxy-created flags: nothing is
  deleted because of a missing DB (proxied objects become "pre-existing").
- Writes must never fail a job: log + metric, retry.
- Sweep every `retention.interval` ±10% jitter; the daemon sweeps
  repo/workflow, the proxy sweeps its volumes.
- `repo`/`workflow`: expired rows → skip if attached (same lock as `Attach`, so
  a starting job can't get a half-deleted dir) → remove the dir.
- Safety rails, each tested:
  - never delete the volume root or anything outside it; resolve with
    `os.Root` / `openat2(RESOLVE_BENEATH)`; never follow symlinks; never cross
    a mount point;
  - refuse to sweep a forbidden path even if validation was bypassed;
  - per-sweep deletion cap, then stop and log;
  - `dryRun` logs and counts, deletes nothing, reports the same set a real
    run would.

### 9. Platforms and runtimes

- Linux only. Add `FUSEProxy` to the platform capabilities
  (`internal/config/platform.go`); macOS rejects retention on
  `shared`/extra volumes at config load. `repo`/`workflow` retention needs
  per-job volumes, already Linux only.
- Runtimes other than Sysbox: covered by GHA-003's capability model (e.g. Kata
  may not see a host FUSE mount).

### 10. Unknowns to settle first (spike, before any implementation)

Run on bbb-invoices with a scratch path, no prod changes, extending
`cmd/volprobe`:

1. **Ownership inside Sysbox.** Kernel 6.8 can't ID-map FUSE mounts (support
   came later as far as known; verify), so today's ID-mapped approach won't
   apply. Check what uid/gid runner uid 1001 sees on a bind-mounted host FUSE
   mount, and whether the proxy can present files with the right ids. This
   only works cleanly if all Sysbox CE containers share one uid mapping
   (believed true for CE; verify).
2. Sysbox accepts a FUSE mount as a bind source; `allow_other` works.
3. `flock`/`fcntl` locks, `mmap`, `rename` across dirs, hard links, large
   files, `O_DIRECT` behaviour through the proxy.
4. Benchmark vs direct mount: untar a large `node_modules`, `go mod download`,
   `docker build` with a cache dir on the volume. Numbers go in the README.
5. Proxy killed mid-job: confirm the failure mode and that the daemon notices.

**Gate:** if 1 or 2 fails, fall back to the alternative in §11 (dedicated
filesystem per volume) and update this RFC.

#### Spike results (2026-10-30, bbb-invoices, scratch path, prod untouched)

Setup: throwaway loopback FUSE on `hanwen/go-fuse/v2` v2.12.1 (static,
`CGO_ENABLED=0`), running as root on the host, `allow_other`,
`default_permissions`, `nosuid,nodev`, attr/entry timeout 1s; bind-mounted into
`bbb-gha-runner:0.2.0` under `sysbox-runc` 0.7.1 CE; kernel 6.8.0-117; host is a
16-vCPU KVM guest (AMD EPYC).

1. **Ownership inside Sysbox: PASS, with uid shifting in the proxy.**
   - Without shifting, runners see everything as `65534` (nobody) and can't
     write: the host FUSE mount is outside the container's user namespace.
   - Sysbox CE uses one fixed mapping for all containers (`/etc/subuid`
     `sysbox:165536:65536`; container uid 0 = host 165536). The proxy shifts:
     caller host uid/gid − 165536 is stored on disk, on-disk ids + 165536 are
     reported back. Runner uid 1001 then sees its files as `1001:1001` and the
     backing dir has `1001:1001`, the same on-disk layout as today's
     ID-mapped mounts. Container root writes as host root (also as today).
   - The shift must be read at runtime (`/proc/<runner pid>/uid_map` or
     `/etc/subuid`), not hard-coded; refuse to proxy for a runner whose map
     differs.
2. **Sysbox accepts a host FUSE mount as bind source: PASS.** `allow_other`
   works; mount options (`nosuid,nodev`) apply.
3. **Semantics through the proxy: all PASS** as runner uid 1001: `mmap`
   write-back, `flock` + `lockf`, rename of files and dirs across dirs, hard
   links, 512 MiB write/read with checksum, `O_DIRECT` open, `user.*` xattrs,
   `fallocate`, unix socket bind. Nested `dockerd` starts in a runner that has
   the proxied mount. The proxy saw exactly the objects runners created
   (`created=4: d1 r1 l1 root-file`); the pre-existing `host-file` was not
   counted.
   - Deleting in the backing dir (what the sweep does) disappears from two
     concurrently running containers within the 1s attr timeout. The real
     proxy must send explicit entry invalidations instead of relying on the
     timeout.
   - Files open in runners show up in `lsof` on the mount (host pids, uid
     165536) and as fds held by the proxy on the backing file, so open-object
     detection from the proxy's own handle table is feasible.
4. **Performance: FAIL for small files, tolerable for large files.** Full
   method, tables, raw output and scripts to reproduce:
   [`tools/gha-scaleset/docs/bench/fuse-proxy-2026-10/`](../../docs/bench/fuse-proxy-2026-10/README.md).
   Summary (FUSE vs direct, inside a Sysbox runner as uid 1001):

   | Workload | Slower through FUSE |
   |---|---|
   | small files (20k × 1 KiB): create, read, tar, rm | 30–170× |
   | per op: create / stat / unlink | ~40× / ~100× / ~50× (3.7–4.8 ms / 0.4–0.6 ms / 1.4–1.7 ms) |
   | large files 0.5–200 MiB, write + `fsync` per file | ~3× |
   | large files, write + one `syncfs` at the end | ~2× (but FUSE `syncfs` doesn't reach the backing fs, see doc) |
   | cold read | ~4× |
   | warm read, default | ~13× |
   | warm read, `FOPEN_KEEP_CACHE` | ~1.1–1.8× overall; ≥ 50 MiB files near direct |

   Neither Sysbox, the uid shift nor the probe is the cause: the same numbers
   come out on the host directly, in plain runc, and with go-fuse's stock
   loopback (~1.4× faster than the probe). **Root cause: cross-CPU wakeup
   latency of this VM** (pipe ping-pong p50 91 µs / p99 1.8 ms vs 3.8 µs /
   13 µs on bare metal); each FUSE request needs at least two wakeups. On bare
   metal the same loopback was only ~5–10× slower for small files.

   Consequences for the design:
   - read-mostly profiles mount directly (§3); only fill profiles pay;
   - the proxy uses `FOPEN_KEEP_CACHE` and long attr/entry timeouts with
     explicit invalidation (safe: only the proxy and its sweep change files,
     unless a direct writable mount exists, §3);
   - the proxy must forward `fsync`/`syncfs` to the backing filesystem;
   - untested levers: `writeback_cache`, `max_background`, FUSE passthrough
     (kernel 6.9+, e.g. Ubuntu 24.04 HWE; data I/O only, not metadata).
5. **Proxy killed mid-job: as feared.** `SIGKILL` → the job's writes fail
   immediately (`ENOTCONN`, "Transport endpoint is not connected"). Restarting
   the proxy on the same path does **not** heal running containers: they keep
   the dead mount until they exit; only new containers get the new mount. The
   daemon can detect it on the host (`stat` → `ENOTCONN`). Surviving proxy
   restarts needs the systemd fd-store approach (§6), not just a restart.

**Gate outcome:** correctness gates (1, 2, 3) pass; the design is feasible.
Performance on bbb-invoices is 30–170× slower for small-file workloads, which
is exactly what CI caches are (`node_modules`, Go module cache, layer dirs),
and ~2–4× for large files. With §3 (fill profiles proxied, read profiles
direct) only cache-fill jobs pay. Decision before implementation: accept that
for fill jobs, or use §11 (dedicated filesystem) for small-file caches on
hosts like this one.

### 11. Alternatives considered

- **Dedicated filesystem per volume** (operator-provided image/partition/LV
  mounted at `hostPath`, marker file at its root, checked before every sweep:
  hostPath is a mount root, no other host mount of the same device, no nested
  mounts, marker matches). Native speed and simple, but it can't tell runner
  data from anything the operator puts there; trust is declared, not observed.
  Fallback if the FUSE spike fails.
- **Claiming a plain directory while empty** (marker + device/inode checks per
  sweep). Can't stop later host writes; weaker than both above.
- **fanotify / inotify / owner-based attribution:** see Context; unreliable.
- **Per-container proxies:** would allow per-job attribution, but retention is
  per volume, so one proxy mount per volume is simpler and gives one clock per
  object.

### 12. Observability

- Logs: one line per deleted object (repo/workflow dir, entry or file), one
  summary per volume per sweep (`objects`, `bytes`, `duration`, `dryRun`,
  `skippedOpen`).
- Metrics (labels `profile`, `volume`; proxy metrics labelled by `path_id`):
  `gha_scaleset_retention_deleted_objects_total`,
  `gha_scaleset_retention_deleted_bytes_total`,
  `gha_scaleset_retention_skipped_open_total`,
  `gha_scaleset_retention_sweep_seconds` (histogram),
  `gha_scaleset_retention_errors_total`,
  `gha_scaleset_retention_last_success_timestamp_seconds`,
  `gha_scaleset_volproxy_up`,
  `gha_scaleset_volproxy_op_seconds{op}` (histogram),
  `gha_scaleset_volproxy_tracked_objects`,
  `gha_scaleset_state_db_errors_total`.

## Acceptance criteria

- [ ] Spike §10 done, results recorded here; gate passed (or RFC switched to §11).
- [ ] `volumes.<name>.retention.{ttl,tti,unit}` parsed (incl. `d`), validated,
      in schema, flags/env, profile merge, `-print-config`, help.
- [ ] §2 rules: grouping by host path, proxy for every writable mount of a
      retention path, conflicting retention and overlapping paths rejected,
      unsafe/non-directory rejected; tests per rule.
- [ ] §3: mount decision per (profile, volume) per the rules table; read-only
      and `retention: ~` writable mounts direct with log/warning; `tti`
      rejected when any mount of the path is direct; keep-cache disabled when
      a direct writable mount exists; tests per table row.
- [ ] repo/workflow: attach/release recorded; expired dirs removed; attached
      ones never (test racing a sweep against an attach).
- [ ] Proxy: only proxy-created objects expire; `entry` and `file` units; open
      objects skipped; deletion visible in all mounts at once; invalidation
      tested with two concurrent mounts.
- [ ] Proxy runs as its own service; daemon restart doesn't affect proxied
      mounts; dead proxy detected before starting runners and in `/readyz`.
- [ ] Safety rails §8 tested (symlink escape, nested mount, cap, forbidden path).
- [ ] Deleting either DB never causes deletion.
- [ ] `dryRun` (and forced first-sweep dry run) delete nothing and report the
      same set a real run would.
- [ ] macOS rejects proxied retention at config load.
- [ ] README "Retention and FUSE" section with benchmark numbers; `deploy/`
      units (`StateDirectory=`, volproxy service).
- [ ] `tools/gha-scaleset/VERSION` bumped (minor).

## Validation

- Unit tests with fake clocks over temp trees; proxy tests against a real FUSE
  mount where `/dev/fuse` is available (skipped otherwise), including two
  mounts of one volume, open-file skip, symlink escape and nested mounts.
- Spike results (§10) on bbb-invoices with a scratch path.
- Live: `ttl: 2m` on a scratch extra volume and on `repo`; create objects via
  a runner; confirm expiry, that a concurrently attached/open object survives,
  and that pre-existing host files are untouched. Then `dryRun` against the
  real `/srv/gha-cache` before enabling.

## Completion
- Commit/PR:
- Date:
- Notes:
