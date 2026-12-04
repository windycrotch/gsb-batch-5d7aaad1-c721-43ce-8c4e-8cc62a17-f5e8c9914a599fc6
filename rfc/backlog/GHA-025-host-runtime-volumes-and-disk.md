---
id: GHA-025
title: Per-job volumes, disk cap and IO limits for host runners
state: TODO
owner: ""
priority: low
depends: [GHA-017]
created: 2026-11-12
found-in: GHA-017 Resolution - host runtime capabilities rejected at load for now
---

# GHA-025 — host runtime: per-job volumes, disk cap, IO limits

## Context

The `host` runtime (GHA-017) declares `LiveVolumes`, `DiskCap` and
`IOLimits` false, so config rejects `volumes.repo/workflow`,
`runner.resources.max.diskMB` and `max.io*` for it.

## Goal

- Per-job volumes: the runner has no user namespace, so a plain bind into
  its slot (already `rslave` inside the sandbox) replaces the ID-mapped
  mount.
- Disk cap: put the overlay upper/work and the runner's Docker data on the
  runner's disk image (`internal/diskimg`).
- IO limits: `IOReadBandwidthMax`/`IOWriteBandwidthMax`/IOPS on the unit.

## Acceptance criteria
- [ ] Capabilities true; config accepts; live checks like GHA-009/GHA-011's
- [ ] arx payment job on a trusted profile (runc or host) passes unchanged

## Completion
- Commit/PR:
- Date:
