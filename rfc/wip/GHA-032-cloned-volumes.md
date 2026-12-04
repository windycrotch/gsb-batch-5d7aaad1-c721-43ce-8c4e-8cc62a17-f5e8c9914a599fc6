---
id: GHA-032
title: Cloned volumes - each runner gets a writable CoW clone of a shared base that trusted jobs refresh (pre-warmed /var/lib/docker)
state: WIP
owner: "dit-darius"
priority: high
depends: []
created: 2026-11-19
found-in: owner discussion 2026-11-19 - a 50-job burst from one PR spends most of its startup pulling, decompressing and writing the same layers 50 times, even with a warm registry cache
---

# GHA-032 — Cloned volumes (pre-warmed `/var/lib/docker`)

## Context

A pull request that starts ~50 jobs at once is slow to start even when the
registry cache already holds every blob. Each runner has its own nested
dockerd and its own empty store, so for every layer of every image it:

1. reads the blob from the cache over the runner bridge (cheap: page cache);
2. decompresses it (gzip, ~100-300 MB/s per core): the CPU cost, x50;
3. writes the uncompressed files into its own store: the disk cost, x50.
   New bytes each time; the page cache can't absorb them.

The registry cache (GHA-006) removed the WAN cost only. The duplication comes
from the DinD model: 50 independent daemons, 50 independent stores.
Measured startup today (`docs/bench/runner-startup-2026-11/results.md`):
15.6 s to the first step for one cold runner, ~8 s of it GitHub-side; the
in-job pulls come on top and are not measured yet.

Rejected alternatives (owner discussion 2026-11-19):

- **Bake images into the runner image.** Doesn't scale: popular images are
  several GB, and some change every few builds.
- **Share running dockerd instances** (per workflow / repo / job). Concurrent
  jobs collide in one daemon (container names, published ports, compose
  projects, `prune`). Sequential reuse is what `runner.sticky` already does,
  and it doesn't help a concurrent burst.
- **Lazy pulling** (SOCI / nydus / stargz snapshotters). Needs a snapshotter
  daemon in every runner (FUSE inside Sysbox), and for nydus/stargz converted
  images. Too many moving parts for the gain.

## Goal

A volume source that gives each runner a **writable copy-on-write clone of a
shared base**. A clone costs about a millisecond and no disk until written.
Selected finished jobs **refresh** the base, so it tracks what jobs actually
use: no image list to maintain.

For `/var/lib/docker` the effect is that a runner starts with images and the
build cache already pulled and extracted, and pays only for what differs. A
burst of 50 runners means 50 independent clones of the same base, so no
daemon is shared and concurrency is unaffected.

The mechanism is content-agnostic: the same volume type works for any path
(a tool cache, `/var/log`, ...). Nothing in it knows about Docker.

## Configuration (agreed shape, owner 2026-11-19; amended by GHA-033, 2026-11-20)

```yaml
volumes:
  dockerdata:                              # any name except shared/repo/workflow
    mountPath: /var/lib/docker             # any path; this one makes it Docker's state
    mode: rwx                              # default for a cloned volume
    flags: [nosuid, nodev]                 # default; restricting flags always allowed, suid/dev need unsafe
    maxSize: 80GiB                         # per runner: base + its own growth (optional)
    source:                                # exactly one source type
      clone:
        backend: btrfs                     # btrfs | zfs
        uri: /srv/gha/docker               # host dir holding the base slots; empty at first
        image: {size: 200GiB, preallocate: true}   # optional: no spare disk -> daemon-managed btrfs image
        maxSize: 50GiB                     # a base never exceeds this (optional; < volume maxSize)
        space: {slack: 1GiB, reserve: 5GiB, warn: 20%}   # optional, these are the defaults (see Free space)
        refresh:
          interval: 10m                    # new data becomes visible no sooner than this
          when:                            # rules ORed, fields ANDed; trusted job facts only
            - repo: '^bigbadbyte/arx-nodes-monorepo$'
              refs: ['^refs/heads/main$']
              workflows: ['^build\.ya?ml$']
              protectedRef: true
              result: success              # aliases: succeeded, failed, canceled, ...
          prepare:                         # applied to a clone before it may become the base
            - { type: files, delete: ['tmp/.*'] }
  toolcache:                               # any number of cloned volumes per runner
    mountPath: /opt/hostedtoolcache
    source: {clone: {uri: /srv/gha/tools}}
```

### A cloned volume is a generic volume

Any volume (not a predefined one) with `source.clone`: any name, any
`mountPath`, any number per runner. It is prepared per runner (a clone of the
active base) and mounted like every other volume: a staging bind carrying its
`mode` and `flags`. Nothing in the setup knows what the volume holds;
`mountPath: /var/lib/docker` is what makes it Docker's state. The only rule
near Docker is a generic mount collision: a volume at or below where
`runner.resources.max.diskMB` mounts its directories (`/var/lib/docker`,
`/home/runner/_work`) is refused. A runtime declares whether it can mount
cloned volumes (`ClonedVolumes` capability; `host` can't).

### `source`

Exactly one type per volume. `hostPath: x` stays the shorthand for a
directory source, so every existing config keeps working unchanged. This
ticket adds only `clone`; another type is a new `VolumeSource` field plus its
validation.

### `flags` (volume level)

How the volume is attached in the runner, the same for every source.
Restricting: `ro`, `noexec`, `nosuid`, `nodev`, always allowed. Loosening:
`suid`, `dev` lift the `nosuid,nodev` default of managed and cloned volumes
and need `unsafe: true`. Nested Docker works on a clone with
`nosuid,nodev,noexec` (measured): overlayfs mounts the layers afresh, so the
flags don't reach nested containers.

### `clone`

- `backend`: the CoW provider, behind the `clonevol.Backend` port
  (`Snapshotter` + `Accounting`, optional `Renamer`, `Freezer`,
  `ReferencedLimit`, `Sizer`), from a registry (`clonevol.Register`).
  `btrfs` (subvolume snapshots, simple quotas) and `zfs` (datasets; a new base
  is an independent copy, `zfs send | receive`, because a zfs clone pins its
  origin; a replaced base still in use is retired and destroyed when its last
  clone ends).
- `uri`: where the base slots live on the host, on the backend's file system.
  With `image.size` the root phase creates a sparse btrfs image and
  loop-mounts it at `uri` (direct I/O, `discard=async`); a raised `image.size`
  grows it on config reload. Backends declare whether they can live on such an
  image (`ImageFS`; zfs can't).
- **Empty at first.** Until the first refresh, runners get an empty clone,
  which is exactly today's behavior.

### Base slots: `active` and `latest`

- Runners always clone **`active`**.
- A refresh writes into **`latest`** (read-only once complete, never mounted).
- Every `interval`, if `latest` is newer than `active`, they swap atomically.
  New runners clone the new `active`; running runners keep their own clone.
- Several qualifying jobs inside one interval each replace `latest`; only the
  newest gets swapped in (last writer wins, harmless).
- `interval` has the same meaning for every future refresh source (e.g. an
  HTTP-fetched base): data becomes visible no sooner than this.
- The previous `active` is kept as a rollback slot
  (`-volume-rollback <volume> -profile <p>`; every volume and profile
  sharing the uri sees it), then deleted.

### `refresh.when`: who may refresh the base

This is authorization, evaluated at job end when every fact is known (the
workflow is known then, unlike at runner start). Rules are ORed; fields in a
rule are ANDed.

- `repo`, `refs`, `workflows`: anchored regular expressions (`^...$`
  implied), like `config.src.origins`.
- `protectedRef`: GitHub's protected-branch flag, set by the driver. A ref
  regex matches names; only this flag says the branch is actually protected.
- `result`: the job result: `success`, `failure`, `cancelled`, `skipped`,
  and aliases (`succeeded`, `successful`, `ok`, `failed`, `fail`, `failing`,
  `canceled`, ...); the CI system's value is normalized the same way.
- `refs`, `protectedRef`: read from the CI system's API at job end (GitHub:
  `GET .../actions/runs/{run}`, `GET .../branches/{b}`; App permissions
  *Actions: Read*, *Contents: Read*, checked at start), only for rules whose
  other fields matched. Fork and pull-request runs never match a ref rule; a
  failed lookup never promotes.
- `fork` (owner 2026-11-20: "allow PRs to refresh the snapshot too, the
  same ones that run normally"): `false` admits only runs whose head is in
  the same repository, so with `events: [pull_request]` pull requests from
  the repo's own branches refresh the base, fork pull requests never do (a
  fork PR runs as the base repo; only the run's head repository tells them
  apart). Same API lookup as `refs`; an unknown head repository counts as a
  fork.
- Facts come only from the CI driver, never from job-supplied configuration
  (GHA-023 §10.2). Jobs that don't match still **use** the base (they write
  only to their own clone) but never refresh it. Fork PRs therefore consume a
  base but can't poison it.
- Default when `when` is absent: never refresh (a seeded or empty base only).

### `refresh.prepare`

Applied to the finished runner's clone before it may become `latest`.
Pluggable steps (registry + strategy, DEVELOPMENT.md §2.3); this ticket ships
`files` (delete paths by regex). The default is no step: the clone is promoted
as it is.

No Docker-specific step. Pruning images or the build cache would remove the
very content the base exists for (owner, 2026-11-19); the size limits below
bound growth instead.

### Size limits

| limit | measures | enforced |
|---|---|---|
| `clone.maxSize` | a base | at refresh: a prepared clone above it does **not** become `latest`; logged, `skipped` with `reason="too_large"` |
| volume `maxSize` | one runner's view, base + own growth | live, a quota on the clone; a job sees "disk quota exceeded". btrfs counts what the runner **wrote** (simple quotas, limit `maxSize - base`), zfs what it **sees** (`refquota`); they differ only when a job deletes base data, and btrfs then refuses earlier. btrfs full qgroups would count like zfs but stalled other runners' writes up to 7.4 s for 3+ minutes after 40 clones were deleted (measured, owner agreed) |

- Both are optional: unset = unlimited.
- With `clone.maxSize` unset, the base grows with every refresh, bounded only
  by its filesystem.
- With volume `maxSize` unset, a runaway job can fill the shared filesystem
  and fail every runner on it.
- Config load: `clone.maxSize < maxSize` when both are set, and at most half
  of `image.size`.

### Free space

Checked every 10 s on every file system the volume can fill: the pool's, and
for a sparse managed image also the host file system holding the image file.
Levels per file system (`source.clone.space`, each a size or a percentage of
that file system), all counted on top of the slack:

| level | default | below it |
|---|---|---|
| `slack` | 1 GiB | never used by gha-scaleset: room to log in and repair |
| `reserve` | min(5 GiB, 20%) | no clone is made and nothing is promoted; the profiles that mount the volume start no runner (their jobs stay queued, `queue_length{reason="space"}`), others keep running; resumes above 1.5 x the reserve |
| `warn` | 20% | alarm only (log, `gha_scaleset_volume_fs_below{level="warn"}`) |

A zfs promotion copies the base: it is skipped (`low_space`) when the copy
would push a file system below its reserve. Runners already running keep
writing (each bounded by its `maxSize`); `image.preallocate: true` makes the
host file system unaffected. (Amended: the first version had a fixed 5 GiB
reserve on the pool only and gave runners an empty plain directory below it.)

### Consistency

A clone is refreshed only from a runner that has **exited**: its processes
(dockerd included) are gone, so the data is quiescent. The snapshot is taken
after the container is confirmed gone (GHA-005 ordering), before its clone is
deleted.

## Metrics

Labels: `volume` (the volume name) on all, plus `uri`, `backend`, `slot`
(`active` | `latest`), `layer` (`pool` | `host`), `level`, `reason`,
`result`.

| metric | what |
|---|---|
| `gha_scaleset_volume_size_limit_bytes` | volume `maxSize` (absent = unlimited) |
| `gha_scaleset_volume_clone_size_limit_bytes` | `clone.maxSize` (absent = unlimited) |
| `gha_scaleset_volume_base_bytes{slot}` | size of `active`, and of `latest` while staged |
| `gha_scaleset_volume_base_age_seconds` | age of `active` |
| `gha_scaleset_volume_clone_bytes{runner,kind}` | per live clone: `kind="own"` (growth past the base) and `kind="total"` |
| `gha_scaleset_volume_fs_used_bytes{layer}` / `_free_bytes{layer}` | each file system the volume can fill |
| `gha_scaleset_volume_fs_level_bytes{layer,level}` | the resolved `warn`, `reserve`, `slack` |
| `gha_scaleset_volume_fs_below{layer,level}` | 1 while below `warn` / `reserve` |
| `gha_scaleset_volume_refresh_total{result,reason}` | `promoted` / `skipped` (`too_large`, `rule`, `low_space`, `ref_lookup`) / `failed` |
| `gha_scaleset_volume_clone_seconds` | histogram: clone creation time |
| `gha_scaleset_queue_length{reason="space"}` | jobs waiting because a volume is below its reserve |

Existing and unchanged: `gha_scaleset_runner_disk_used_bytes{mount}`,
`gha_scaleset_job_disk_used_bytes`, `*_volume_attach_total`.

## Scope

In: generic cloned volumes (`source.clone` on any volume, any number per
runner) with volume-level `flags`; the backend port and registry with
`btrfs` and `zfs`; the managed btrfs image; the two-slot refresh; `when`
rules incl. `refs`/`protectedRef` from the API; the `files` prepare step;
size limits; the free-space levels with queuing; metrics; rollback by
volume; docs, schema, examples.

Out: HTTP-fetched bases (later refresh source); seeding a base from another
volume (later); other source types (`loop`, `device`, ...); per-workflow
selection of the base at runner start (not possible with GitHub scale sets:
the job is bound to the runner after it started; a dedicated scale set per
heavy workflow, routed by `runs-on`, gives per-workflow bases with config
only); the cache singleflight for cold pulls (separate ticket); GHA-023's
hub-owned image store.

## Spike (gates the implementation)

On bbb-invoices, scratch btrfs pool (loop image), outside the production
profiles:

1. Nested overlay2 on a btrfs clone bound at `/var/lib/docker` inside a
   Sysbox runner: dockerd starts, pulls, builds, runs.
2. Sysbox ID shifting: does Sysbox walk/chown the bound clone at start? Time
   and rewritten bytes for a 20 GB base with ~500k files.
3. Quota: btrfs simple quota on a clone, set to `maxSize - base`; the job
   sees EDQUOT, other runners unaffected.
4. A clone of a base taken from an exited runner: does its dockerd start
   cleanly (stale pid/lock files, containers left behind)?
5. Burst of 50 runners on clones of one warm base vs. empty: per-job time
   to first pull done, iostat, CPU (extends the startup bench).

Results go into `docs/spikes/cloned-volumes-2026-11/`.

## Acceptance criteria

Status 2026-11-20, branch `feat/gha-032-cloned-volumes` (rebased on GHA-035,
0.20.0). The text above includes the accepted amendment
[GHA-033](../archive/GHA-033-rfc-amendment-gha-032-cloned-volumes.md).

- [x] Spike items 1-5 done, results recorded, no blocker
      (`docs/spikes/cloned-volumes-2026-11/`).
- [x] Generic cloned volumes: `source.clone` on any volume, any name,
      `mountPath` and number per runner, in config, schema and `-h`;
      nothing content-specific in the setup (`TestSeveralClonedVolumes`,
      `TestCloneVolumesOfDaemon`, `TestRunnerVolumeMounted`); existing
      volume configs unchanged (runner-spec golden identical).
- [x] Volume-level `flags` (allowlist; loosening needs `unsafe`); nested
      Docker works under `nosuid,nodev,noexec` (measured live).
- [x] `clone` source with the `btrfs` and `zfs` backends behind the port,
      from a registry; `FakeClone` in `internal/testutil`. Both pass the same
      live cycle (2026-11-20).
- [x] Two-slot refresh (`latest` -> `active` no sooner than `interval`,
      `previous` kept); running runners keep their clones;
      `-volume-rollback <volume>`.
- [x] `when` rules on driver facts only; a non-matching job (fork PR,
      other repo, other event) never changes `latest` (tests); `result`
      aliases; `refs`/`protectedRef` from the REST API, verified against
      real GitHub with a read-only PAT (2026-11-20).
- [x] `files` prepare step; no Docker-specific logic in the volume code.
- [x] Size limits as in the table; skip-on-too-large with log and metric;
      the btrfs/zfs counting difference measured and documented.
- [x] Free-space levels per file system (slack, reserve, warn; pool and
      host for a sparse image); the gate holds the profile's runners back
      and reopens with hysteresis, measured live (gate closed at 3055 MiB
      free on a 12 GiB pool, reopened at 5103 MiB).
- [x] Metrics as listed, with tests.
- [x] Live on bbb-invoices: scratch profile (own scale set) with a cloned
      `/var/lib/docker` on a btrfs pool; refresh cycle verified with real
      GitHub jobs; burst of 6: 45 s with clones vs 659 s empty.
- [x] Managed image for hosts without a spare disk (`source.clone.image`,
      btrfs, direct I/O, `discard=async`; `image.size` grown on config
      reload), live-tested on a scratch image.
- [x] README ("Cloned volumes", "Filesystem for the cloned volume",
      "GitHub permissions", volume fields, metrics), examples 19 (every
      field, `TestCloneExampleCoversEveryField`) and 99 (a cloned tool
      cache), `-h` snippet (loads and validates,
      `TestVolumesHelpCloneSnippetLoads`), schema, PROJECT.md invariant 16.
- [x] GHA-033 accepted (owner, 2026-11-20) and folded into this text.
- [ ] A live run of the reworked daemon (generic volumes, gate) with real
      GitHub jobs on a scratch profile.
- [x] Merged to `main` (owner, 2026-11-20; merge commit `eb98a75`, no
      VERSION bump).
- [ ] Release (VERSION bump; goes out with GHA-035's 0.20.0 changes) and a
      production rollout decision. Staged, not active, on ci-host-1:
      `/opt/gha-scaleset/STAGED-0.20.md`.

## Implementation notes (2026-11-19)

- **`refs` and `protectedRef` from the REST API** (QUESTIONS.md Q8). The
  scale-set job messages carry no git ref and no protection flag, and the
  job's own `GITHUB_REF` can't be trusted. The GitHub driver implements an
  optional `ci.RefFacts`: `GET .../actions/runs/{run}` (+ `.../branches/{b}`
  for `protectedRef`) with the pool's credentials, only for rules whose
  other fields matched. Fork and PR runs never match; a failed lookup never
  promotes. App permissions *Actions: Read*, *Contents: Read*, checked at
  start (2026-11-20; first version refused the fields).
- **`uri`** (QUESTIONS.md Q9): on the backend's file system, or, with
  `image.size`, on a btrfs image the root phase creates and loop-mounts
  (owner 2026-11-20). The backend registry says which backends allow an
  image (`clonevol.Info.ImageFS`); `internal/diskimg` got a file-system
  registry (ext4, btrfs) and direct I/O (GHA-034).
- **Backends are registered** (`clonevol.Register`, `New`, `Lookup`,
  `Names`): config validation, schema enum and help come from the
  registry; adding a backend is a new type plus one `Register` call.
- **Dependency** (DEVELOPMENT.md §2.7): `github.com/golang-jwt/jwt/v5`
  moved from indirect to direct: the REST client mints the GitHub App JWT
  for the installation token. It was already in the module graph through
  `actions/scaleset`, which doesn't expose its token; the standard library
  has no JWT signer, and hand-rolling RS256 JWTs is riskier.
- **zfs backend** (QUESTIONS.md Q10): bases are independent copies (`zfs
  send | receive`), not clones, because a zfs clone pins its origin;
  replaced bases still in use are retired and collected later; `refquota`
  caps base + growth. Needs `zfs allow` delegation.
- **Sizes** (QUESTIONS.md Q10): with simple quotas a snapshot's qgroup
  counts only what it wrote (a promoted 4.2 GB base read as 16 KiB). Base
  sizes come from `btrfs filesystem du` once per generation (cached); the
  per-runner quota stays a qgroup limit on exclusive bytes, set to
  `maxSize - base`.
- **CAP_FOWNER** (found live): a runner's dockerd leaves its clone owned
  by root; btrfs snapshots only for the owner or with CAP_FOWNER. The
  dropped daemon keeps it when a cloned volume is configured.
- **Result ordering** (found live): containers usually exit before
  GitHub's job-completed message. Capacity is released at once; the
  clone waits up to 2 min for the result, then is offered with it or
  released unpromoted.
- **Generic volumes** (2026-11-20, GHA-033 row 5): the first version had a
  predefined `volumes.docker` at a fixed `/var/lib/docker`, wired as the
  runner's disk. Now the scaler has a generic `RunnerVolume` port (prepare a
  mount per runner, release after the container is gone; optional
  `Refresher`, `Gate`, `Lister`); a cloned volume is one implementation and
  is mounted like any other volume. runc's anonymous `/var/lib/docker`
  volume is skipped whenever a configured mount covers that path.
- **Free space** (2026-11-20, GHA-033 row 10): `clonevol.Space` holds the
  layers and the hysteresis, pure logic with injected `Stat`; the pool
  refuses clones and promotions while short, the daemon's gate holds new
  runners back. The empty-directory fallback is gone (it wrote to the host
  disk that may be the one running out). Found live: a reserve counted from
  zero left only 1.4 GiB above the slack on a 12 GiB pool, so the levels are
  counted on top of the slack.

## Related

- GHA-026 `runner.sticky`: sequential reuse of one runner's state. A cloned
  volume with every job refreshing it covers that use case; whether sticky
  is then expressed as a cloned volume is decided after this ticket.
- GHA-027 registry-backed buildx cache: complementary (shares build cache
  without a base).
- GHA-001 volume retention, GHA-025 host-runner volumes: other volume work,
  no overlap.
- GHA-023: per-job facts and trust (§10.2); the hub would own clone backends.

## Completion
- Commit/PR:
- Date:
- Notes:
