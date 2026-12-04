---
id: GHA-008
title: Per-runner (per-job) resource metrics - CPU, memory, disk, network, labelled with workflow and job
state: DONE
owner: "dit-darius"
priority: medium
depends: [GHA-007]
created: 2026-11-06
found-in: operator request: "how hungry are the jobs"
---

# GHA-008 — Per-runner resource metrics

## Context

`/metrics` has runner counts and job timings, nothing about what a job
consumes. bbb-invoices uses cgroup v2; every runner container has
`cpu.stat`, `memory.stat`, `memory.peak`, `io.stat`, `*.pressure` and
`memory.events` under
`/sys/fs/cgroup/system.slice/docker-<id>.scope`, and a network namespace
with interface counters.

## Goal

Per running runner and per finished job: CPU, memory, disk and network use,
labelled with profile, runner, repository, workflow and job, in the daemon's
`/metrics` (segment `runners`, GHA-007).

## Design

### Series (labels: profile, scale_set, runner, repo, workflow, job)

| Area | Series | Source |
|---|---|---|
| CPU | `runner_cpu_seconds_total{mode="user\|system"}`, `runner_cpu_throttled_seconds_total`, `runner_cpu_limit_cores` | `cpu.stat`, `cpu.max` |
| Pressure | `runner_pressure_seconds_total{resource="cpu\|memory\|io",kind="some\|full"}` | `*.pressure` (the per-container stand-in for idle/iowait) |
| Memory | `runner_memory_bytes{type="anon\|file\|kernel\|sock\|shmem"}`, `runner_memory_peak_bytes`, `runner_memory_limit_bytes`, `runner_oom_kills_total` | `memory.stat`, `memory.peak`, `memory.max`, `memory.events` |
| Disk I/O | `runner_io_bytes_total{op="read\|write",device}`, `runner_io_ops_total{op,device}` | `io.stat` (major:minor → device name) |
| Disk use | `runner_disk_used_bytes{mount}` | writable layer + runner's `/var/lib/docker`; tree walk every 60s (or image file usage with GHA-009 per-runner disks) |
| Network | `runner_network_bytes_total{direction="rx\|tx"}`, `runner_network_packets_total{direction}`, `runner_network_errors_total{direction}` | container netns interface counters |
| Job | `runner_job_info{repo,workflow,job,run_id}` = 1 | job-started event |

Not available per container (documented): idle/iowait/nice CPU states
(host-wide only), RSS/VSZ (per process; `anon` is the RSS-like measure).

### Per-job summaries (bounded cardinality)

Runner series end with the runner (one job each). For history without
unbounded series: on job completion observe histograms labelled by
profile/repo/workflow/job (no runner, no run id):
`job_cpu_seconds`, `job_memory_peak_bytes`, `job_io_bytes{op}`,
`job_network_bytes{direction}`, `job_disk_peak_bytes`.

### Collection

Read cgroup files on scrape (cheap); disk tree walks on a 60s ticker, cached.
Root needed for some cgroup/netns reads → part of the privileged helper set
(GHA-009) or kept as a capability. Linux only (platform capability check).

## Acceptance criteria

- [x] Collector for cgroup v2 + netns, tested against fixture files.
- [x] Labels incl. workflow and job; series removed when the runner is gone.
- [x] Per-job histograms on completion.
- [x] Segment `runners` in `/metrics`; README table; VERSION 0.4.0.

## Validation

Fixture-based unit tests; live: a CPU/memory/IO/network-heavy test job on
bbb-invoices, compare with `docker stats`.

## Completion
- Commit/PR: see `git log -- rfc/archive/GHA-008-per-runner-resource-metrics.md` (gha-scaleset 0.4.0)
- Date: 2026-11-06
- Notes:
  - `internal/resources` reads cgroup v2 (`cpu.stat`, `cpu.max`,
    `*.pressure`, `memory.stat/peak/max/events`, `io.stat` with device names
    from `/proc/partitions`) and `/proc/<pid>/net/dev`; disk via block-count
    walks of the overlay upperdir (from the init's mountinfo) and Sysbox's
    per-container `/var/lib/sysbox/docker/<id>` (where the runner's own
    `/var/lib/docker` lives), refreshed every 60s.
  - Live check on bbb-invoices with a synthetic load (8s busy loop at 2
    cores, 300 MiB buffer, 200 MiB direct write, one https request): 8.1s
    user CPU, 311 MiB peak, 200 MiB written, network matches `docker stats`.
    `docker stats` shows host memory for Sysbox containers; the cgroup
    values are authoritative.
  - 0.4.1: runner -> job persisted in the daemon state dir, so runners
    adopted after a daemon restart keep their repo/workflow/job labels (found
    deploying 0.4.0: adopted runners had empty labels).
  - Per-job histograms are observed from the final sample right before the
    container is removed (scaler `BeforeRemove` hook, first attempt only).
