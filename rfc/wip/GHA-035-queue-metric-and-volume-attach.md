---
id: GHA-035
title: Job-wait queue-length metric (profile+reason) and faster per-job volume attach
state: WIP
owner: "dit-darius"
priority: high
depends: []
created: 2026-11-19
found-in: fleet metrics (monitoring.example.com) - runner_prep_phase_seconds shows volumes ~35s p50 / 56s p90 on every host; and there is no metric for why jobs wait in the queue (slots vs resources)
---

# GHA-035 — Queue-length metric and faster volume attach

Two independent, small troubleshooting/bugfix changes bundled because both
are about startup observability and latency. No design/featureset change.

## Context

### A. No visibility into *why* jobs wait

`runner_prep_phase_seconds{phase="dispatch"|"admission"}` hits the histogram's
top bucket (300s / saturated) on busy hosts, but there is **no gauge for the
current queue**: how many jobs are waiting for this profile right now, and
why (all runners consumed vs a resource request — cpu/memory/disk — not met
vs reserved for a higher-priority profile). Operators can only infer it from
the per-job prep histograms after the fact.

The daemon already computes the "why" on every event:
- demand per profile is `ev.Demand = msg.Statistics.TotalAssignedJobs`
  (`internal/driver/github/github.go`): a **count** of jobs assigned to the
  scale set, not a per-job list.
- `reconcile` calls `Ledger.TryBook` (`internal/scaler/admission.go`), which
  returns a `Refusal` with `Short` (cpus/memory/disk/memAvailable) or
  `Blocked` (reserved for a waiting higher-priority profile); and the budget
  (root `maxRunners`) gates slots.

**Honest label limit:** for GitHub scale sets the *waiting* backlog is only a
number. Per-`repo`/`workflow`/`job` labels are **not available** for queued
work (that metadata exists only once a specific job is offered/started). So
the queue gauge carries `profile` and `reason` only. Per-repo attribution is
out of scope here (would need a different CI message than scale-set
statistics).

### B. `volumes` phase ~35s (the real latency)

`runner_prep_phase_seconds{phase="volumes"}` is ~31-40s p50 and ~56s p90 on
**every** runner host (hoster-b-1, ci-host-1, ci-ci-rack-1, ci-ci-rack-2). This phase is
`JobHook -> JobReady` in `image/job-started.sh`: the in-container hook polls
`/proc/self/mountinfo` every 0.5s until the per-job repo/workflow volumes
appear, attached by the daemon on the job's `Started` event.

Root cause (from code):
- the mount itself is three syscalls (`open_tree` + `mount_setattr(IDMAP)` +
  `move_mount`, `internal/runtime/repovol_linux.go`) — microseconds, not
  seconds.
- `Scaler.HandleEvent` holds `s.opMu` for the whole event and calls
  `attachJobVolumes` **inline and sequentially** for every started job
  (`internal/scaler/scaler.go:332-337`), before `reconcile` (which does
  `docker create`/`start`, seconds each). On bursty matrix shards, a job's
  `Started` processing — and thus its attach — waits behind other per-message
  work in the single event loop. The ~35s is mostly *time to reach the
  attach*, not the attach.

There is **no metric** that splits this: `volume_attach_total` is a
success/fail counter with no timing, and the `volumes` phase can't say
whether the time was before or during attach.

## Goal

1. A **queue-length gauge** `gha_scaleset_queue_length{profile,reason}` so an
   operator can see, live, how many jobs each profile has waiting and why
   (`slots` | `cpus` | `memory` | `disk` | `memAvailable` | `reserved`).
2. Cut the `volumes` phase by attaching per-job volumes **off the event loop**
   so it no longer waits behind unrelated message processing, and add a
   **daemon-side attach timing** histogram so the split (queued vs mount) is
   visible. Secondary: tighten the hook's poll so the final wait is not
   rounded up by 0.5s.

Timestamped events that would bloat `/metrics` (per-job attach moments) stay
in the existing structured logs (`runner prep … phases=…`, `volume
attached`), not new high-cardinality series.

## Design

### A. Queue-length gauge

- New gauge `gha_scaleset_queue_length{profile,reason}` in the metrics
  recorder (`internal/metrics`), set on each `publishState`/reconcile.
- The scaler computes, per reconcile, the waiting backlog
  `waiting = max(0, target - len(runners))` and classifies the current
  blocking reason for this profile:
  - `slots` — budget/`maxRunners` reached (`Budget` full or
    `have >= maxRunners`);
  - one of `cpus|memory|disk|memAvailable` — from the `Refusal.Short`
    returned by the latest `TryBook`;
  - `reserved` — `Refusal.Blocked != ""` (room held for a higher-priority
    profile);
  - when `waiting == 0`, the gauge is 0 for every reason (reset).
- Cardinality: `profile` (bounded, your profiles) × `reason` (fixed small
  set). Safe. The gauge is **set** (not incremented) each cycle and zeroed
  for reasons that don't apply, so stale labels don't linger.
- Reuses the `Refusal` the scaler already has; no new admission logic.

### B. Volume attach off the event loop + timing

- Move `attachJobVolumes` out of the synchronous `HandleEvent` path into its
  own goroutine per started job (as `notePrep` already runs), so one job's
  attach neither waits behind, nor blocks, other message processing or
  `reconcile`. Guard shared state with the existing `s.mu`; keep per-runner
  ordering (a runner's attach still happens once, before the hook times out).
- The hook already fails the job if volumes don't appear within
  `RUNNER_VOLUME_WAIT_SECONDS` (default 60s), so correctness is unchanged:
  the attach still must land before that deadline; we only remove the
  self-inflicted queueing.
- Add `gha_scaleset_volume_attach_seconds{kind,phase}` histogram:
  - `phase="scheduled"`: `Started` received -> attach goroutine starts
    running (shows event-loop/queueing delay);
  - `phase="mount"`: attach start -> mount done (shows the syscall cost).
  This makes the ~35s self-explaining and proves the fix.
- `image/job-started.sh`: tighten the poll — spin at 50ms for the first
  ~2s, then fall back to 0.5s — so once the daemon attaches, the hook
  notices within tens of ms instead of up to 0.5s. No behavior change,
  only latency.

## Acceptance criteria

- [x] `gha_scaleset_queue_length{profile,reason}` exposed; `reason` in
      `{slots,cpus,memory,disk,memAvailable,reserved}`; sums to the waiting
      backlog; zeroed when nothing waits. (`TestQueueLengthReason`,
      `metrics_test`)
- [x] `attachJobVolumes` runs off `HandleEvent`'s locked path; event
      processing for other jobs does not wait for a slow attach.
      (`TestAttachDoesNotBlockEventLoop`)
- [x] `gha_scaleset_volume_attach_seconds{kind,phase}` exposed with
      `scheduled` and `mount` phases. (`metrics_test`)
- [x] Hook poll tightened (50ms spin first ~2s, then 0.5s); hook still fails
      the job if volumes miss the deadline; bash syntax + existing tests
      green.
- [x] README metrics section documents both new series; schema unaffected
      (no config change); `make gate` green; VERSION bumped (0.20.0).
- [~] Live on a runner host: deployed 0.20.0 + `gha-runner:0.20.0` on
      ci-host-1 (2026-11-20). `queue_length` is live and scraped into
      VictoriaMetrics (90 series = 15 profiles x 6 reasons, 0 while idle);
      `volume_attach_seconds` registered and exposed. Baseline recorded for
      the before/after: `volumes` p50 34.7s / p90 52.5s (6h to deploy).
      **Pending job load:** the fleet was idle after deploy, so the attach
      timing split and the `volumes`-phase drop still need a job window to
      observe. The other hosts (hoster-b-1, ci-ci-rack-1, ci-ci-rack-2) remain on
      0.18.5; roll them forward after confirming the drop on ci-host-1.

## Validation

- Unit tests in `internal/scaler` (queue reason classification; attach not on
  the locked path) and `internal/metrics` (both new series).
- Live before/after on ci-host-1 (reachable as root) and/or an unus host:
  compare `runner_prep_phase_seconds{phase="volumes"}` p50/p90 and the new
  `volume_attach_seconds` split in Grafana; watch `queue_length{reason}`
  during a saturated matrix run.

## Completion
- Commit/PR: 0d0bd86 on main; released gha-scaleset-v0.20.0.
- Date: 2026-11-20 (code done; live before/after pending a job window)
- Notes: implemented + released + deployed to ci-host-1. queue_length live
  in Grafana; volumes-phase before/after and attach-timing split to be
  captured on the next CI load window, then roll the remaining hosts to
  0.20.0.
- Notes:
