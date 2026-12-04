---
id: GHA-011
title: Runner resources - explicit min (admission + floors) and max (limits), host capacity
state: DONE
owner: "dit-darius"
priority: medium
depends: [GHA-009]
created: 2026-11-09
found-in: operator question - overcommit heavy (30-CPU) and normal pipelines on one server without dedicating hardware
---

# GHA-011 — Runner resources: `min` and `max`

## Context

- Per-runner resources today are **limits only**: `runner.cpus` (CFS quota),
  `memoryMB` (hard cap, no swap), `pidsLimit`, `diskMB` (ext4 image, sparse),
  `ioReadMBps`/`ioWriteMBps` (`io.max`), `ioWeight` (`io.weight`), plus slices
  for all runners / per profile (`limits.cpus`, `limits.memoryMB`).
- Nothing is reserved and nothing is admitted: a runner starts whenever
  `maxRunners` allows. Overcommitting CPU is fine (overlapping jobs share and
  slow down); overcommitting memory can end in the OOM killer, also hitting
  the prod containers on a shared server.
- No CPU share setting: overlapping jobs split CPU evenly whatever their
  size. No network limits at all. No IOPS limits.
- Goal of the operator: put rare heavy pipelines (e.g. 30 CPUs) and everyday
  ones on one machine (e.g. 32 cores) instead of dedicating hardware, and
  have a heavy job **wait** when the room isn't there instead of slowing or
  killing everything.

## Decisions (2026-11-11)

- **Network shaping split out** to GHA-014 (backlog): tc/HTB + ifb, needs
  `CAP_NET_ADMIN` and a spike first, independent of the rest. No `netMbps`
  keys here; `host.capacity` has no `netMbps`.
- Naming: `runner.resources.{min,max}`, `runner.priority`,
  `runner.resources.maxWait`; `host.capacity` / `host.reserve` at the root.
- **Old keys removed** (no aliases): `runner.cpus`, `memoryMB`, `pidsLimit`,
  `diskMB`, `ioReadMBps`, `ioWriteMBps`, `ioWeight` are rejected in YAML,
  flags and env with an error naming the replacement. Same defaults under
  the new names (`max.cpus` 4, `max.memoryMB` 10240, `max.pids` 16384).
- **No `min` = no admission**: nothing is booked, starts behave exactly as
  today. Admission only gates profiles that set a `min`.

## Findings (bbb-invoices, Docker 29.1, systemd 255, cgroup2 with `memory_recursiveprot`)

- Docker sets every floor itself, no cgroup writes by the (unprivileged)
  daemon: `--cpu-shares` -> `cpu.weight`, `--memory-reservation` ->
  `memory.low`, `--device-{read,write}-iops` -> `io.max riops/wiops`
  (verified on a test container).
- `memory.low` is void where runners run today: their scopes are in
  `system.slice` (`memory.low` 0), and with `memory_recursiveprot` a child's
  effective protection is bounded by its parent's. So **as soon as any
  `min.memoryMB` is set, runners go into `gha-runners.slice`** (as with
  `limits.*`) with `MemoryLow=` = allocatable memory on the root slice and
  `MemoryLow=infinity` on the profile sub-slices; protection only covers
  what is used, so unused booking costs nothing.
- `cpu.weight` only competes among siblings. Runner floors are relative to
  each other inside `gha-runners.slice`; the slice itself gets
  `CPUWeight = 100 x allocatable / reserve cpus` against `system.slice`
  (weight 100, holds the prod containers), so under full contention runners
  as a whole get about their allocatable share.

- The shares -> `cpu.weight` mapping depends on the OCI runtime: runc
  1024 -> 100, 2048 -> 174, 12288 -> 742; sysbox-runc linear, 1024 -> 39,
  12288 -> 469, but its default (no shares) is 100. A runner left at the
  default would outweigh a 1-CPU min (39) under sysbox, so with admission on
  every runner gets explicit shares (no min: 0.1 CPU); weights are then
  proportional among runners whatever the runtime.
- `--blkio-weight` is written as `io.bfq.weight`, which exists only with
  the BFQ I/O scheduler. bbb-invoices runs `none` (no BFQ module): every
  container start failed ("openat2 .../io.bfq.weight: no such file"), in
  the first live run. The I/O floor is now only set when some disk uses
  BFQ (the old `runner.ioWeight` had the same latent failure).
- Runner cgroups in `gha-runners*.slice` live at
  `gha.slice/gha-runners.slice/gha-runners-<p>.slice/docker-<id>.scope`; the
  per-runner metrics only looked in `system.slice`, so runners under
  `limits.*` (GHA-009) had no resource metrics. Fixed with this RFC.

## Goal

1. Explicit per-runner `min` (guaranteed: admission + kernel floors) and
   `max` (limits) for every resource, in one place.
2. The daemon starts a runner only if every `min` fits into what the host
   has left; otherwise the job stays queued at GitHub (as at `maxRunners`).
3. Heavy runners can't be starved by a stream of small ones.
4. Disk IOPS max. (Network: GHA-014.)

## Design

### Config

```yaml
host:                               # root only
  capacity: {cpus: auto, memoryMB: auto, diskMB: auto}                 # auto = detected
  reserve:  {cpus: 2, memoryMB: 8192, diskMB: 51200}                    # never given to runners (OS, prod)
runner:
  resources:
    min: {cpus: 8,  memoryMB: 16384, diskMB: 40960}                     # guaranteed; admission
    max: {cpus: 30, memoryMB: 49152, diskMB: 81920, pids: 16384,        # limits (as today)
          ioReadMBps: 400, ioWriteMBps: 200, ioReadIOPS: 5000, ioWriteIOPS: 2000}
    maxWait: 30m                    # waiting longer: warning + metric (no eviction)
  priority: 10                      # who gets room first when several profiles wait (higher first)
```

- Keys per resource (each optional; unset `min` = 0 = no guarantee, unset
  `max` = unlimited): `cpus`, `memoryMB`, `diskMB`; `max` also
  `ioReadMBps`, `ioWriteMBps`, `ioReadIOPS`, `ioWriteIOPS`, `pids`.
- `min <= max` per resource (validated); `min` without `max` means max = min
  for memory and disk (a guarantee must be capped to be bookable), unlimited
  for CPU and network (share the rest when idle).
- `host.allocatable = host.capacity - host.reserve` per resource.
  `capacity: auto` = detected (cores, MemTotal, free space of the runner
  disk's filesystem at start).
- Profiles: `resources.max.*` are ceilings (may only lower the root's, as
  today); `resources.min.*` are free (a profile may ask for more than the
  root's min, but not more than its own max); `priority` free.
- Old keys are removed (see Decisions). `runner.ioWeight` is replaced by the
  weight derived from `min.cpus`. `limits.*` (slices) stay as they are:
  totals for the server / a profile, enforced by the kernel.

### Admission (min)

- The daemon keeps a ledger over all profiles: `inUse[r]` = sum of `min[r]`
  of every runner it tracks (idle, busy, pending removal: a runner keeps its
  booking until its container is confirmed gone, like the `maxRunners` slot).
- A runner starts only if for every resource `inUse + min <= allocatable`,
  in addition to `maxRunners` and the global budget. Otherwise the start is
  deferred; GitHub keeps the job queued; the daemon retries when a runner
  goes away (and on each tick).
- Accounting, not measurement: deterministic, no flapping. One safety net:
  memory admission also requires `MemAvailable >= min.memoryMB` (things
  outside the ledger, like prod containers, use memory too); refused starts
  log which resource was short.
- Adoption after a restart books the adopted runners at their profile's
  current `min`.
- Startup refuses a profile whose `min` alone exceeds `allocatable` (it could
  never start) and warns when the sum of all profiles' `minRunners x min`
  exceeds it (warm runners won't all fit).

### No starvation

- Waiting profiles are queued in `priority` order, then FIFO. While the head
  of the queue is waiting for room, profiles behind it may only start
  runners that would still leave the head's `min` free once the head's
  blockers finish (i.e. they can't take the room the head waits for). In
  practice: a 30-CPU job that is waiting stops new 4-CPU runners from
  starting until it got its room; running ones are never killed.
- Optional `resources.maxWait` per profile: after this, log a warning and
  expose it in metrics (no eviction).

### Floors while running (kernel)

| Resource | `min` | `max` |
|---|---|---|
| CPU | `--cpu-shares` = 1024 x `min.cpus` (as kubelet does for requests) -> `cpu.weight`; with admission on, no min = shares of 0.1 CPU (see Findings) | CFS quota (`--cpus`) |
| Memory | `--memory-reservation` = `min.memoryMB` -> `memory.low` (runner in `gha-runners.slice`, see Findings) | `memory.max` (`--memory`), no swap |
| Disk space | booked in the ledger against free space | ext4 image size (`max.diskMB`) |
| Disk I/O | `--blkio-weight` = clamp(10..1000, 100 x `min.cpus`) (no hard floor exists in Linux) | `io.max` rbps/wbps/riops/wiops |

- All set by Docker at container create; the daemon writes no cgroup files.
- Pinning cores (cpuset) is deliberately not used: it would waste idle
  cores, the opposite of the goal.

### Network shaping

Moved to GHA-014.

### Metrics and logs

- `gha_scaleset_host_allocatable{resource}`, `..._host_booked{resource}`,
  `..._admission_deferred_total{profile,resource}`,
  `..._admission_wait_seconds` histogram (decision blocked → started), and
  the prep phase `admission` (rfc prep metrics) so the job wait shows it.
- Log line on every deferral: which resource, needed vs free, who holds it.

## Acceptance criteria

- [x] Config `host.capacity/reserve`, `runner.resources.{min,max,maxWait}`,
      `runner.priority`; schema, flags/env, `-print-config`, examples
      (incl. a heavy + normal profile on one host); old keys rejected with
      the replacement named.
- [x] Ledger + admission across profiles; deferral keeps jobs queued; booked
      until confirmed removal; adoption books.
- [x] Anti-starvation by priority/FIFO; tests: a stream of small jobs can't
      delay a waiting heavy job indefinitely.
- [x] `cpu.weight`, `memory.low` (effective, in `gha-runners.slice`), IOPS
      limits applied and verified on a live runner.
- [x] Metrics/logs above; README section with the k8s comparison.
- [x] Live check on bbb-invoices: two 12-CPU-min profiles on 16 cores, second
      job waits until the first finishes
      ([results](../../docs/spikes/admission-2026-11/results-bbb-invoices-2026-11-11.txt)).
      "Normal jobs keep their floor" under contention was not run live (see
      Notes); the floors themselves are verified on the live runner cgroup.

## Open points

- Per-job sizing is impossible with GitHub's flow (the job is known only
  after the runner is up); sizes are per profile/label. A future driver
  feature could read labels like `cpus-30` from the job request if GitHub
  ever exposes them before assignment.

## Completion
- Commit/PR: 0.11.0 (a893989), d726c30, 0.11.1 (fixes from the live check).
- Date: 2026-11-11
- Notes:
  - Live check (scratch daemon, profiles adma/admb, min 12 CPUs / 4 GiB each,
    allocatable 16 CPUs): admb's runner booked 12, adma deferred ("not enough
    cpus ... held by admb=1"), maxWait warning after 25 s; adma's job started
    23 s after admb's runner was removed (prep phase admission=84.6 s); while
    adma waited, admb's next runner was refused with "room is reserved for
    waiting profile adma". Booked 12 of 16 while waiting, 0 at the end.
  - Floors on the live runner (sysbox-runc): cpu.weight 469 (12288 shares),
    memory.low 4 GiB, io.max riops=4000 wiops=1500; runner in
    gha.slice/gha-runners.slice/gha-runners-admb.slice; root slice
    memory.low = allocatable, cpu.weight 800 (100 x 16/2); profile slices
    MemoryLow=infinity. Resource metrics work for runners in the slice.
  - Found and fixed on the way: Docker's blkio weight needs BFQ (container
    starts failed on bbb-invoices, scheduler `none`; the old ioWeight had the
    same latent bug) -> skipped with a log line without BFQ; runner cgroups in
    gha-runners*.slice were invisible to the resource metrics (also for
    limits.* since GHA-009) -> CgroupDir searches the runner slices; sysbox
    maps shares to weight linearly from 39, so runners without a min now get
    explicit shares (0.1 CPU) when admission is on.
  - Not run live: a contention test of "normal jobs keep their floor" (CPU
    share under load). It follows from cpu.weight/memory.low, which are in
    place and verified; measuring it needs synthetic load on several
    runners at once and is left to a follow-up if wanted.
  - Probe tooling lessons: two probes running at once deleted each other's
    scale sets; the probe now takes a lock and cleans up on TERM. The probe
    config lacked registryCache, so each scratch start rewrote the shared
    gha-ci firewall chain without prod's cache rule: prod runners pulled
    directly from upstream 00:17-00:43 (jobs succeeded). Restored by the
    0.11.2 prod restart; product fix tracked in GHA-015.
