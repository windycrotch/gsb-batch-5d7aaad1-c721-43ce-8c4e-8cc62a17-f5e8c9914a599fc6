---
id: GHA-033
title: "RFC amendment: GHA-032 cloned volumes - as implemented (ref facts via API, zfs copies, managed image, names)"
state: DONE
owner: "dit-darius"
priority: high
depends: []
created: 2026-11-20
found-in: GHA-032 implementation and live runs on bbb-invoices 2026-11-19/20; owner answers to QUESTIONS Q8-Q10 and the loop-device discussion 2026-11-20
---

# GHA-033 — RFC amendment: GHA-032 as implemented

## Context

[GHA-032](../wip/GHA-032-cloned-volumes.md) (WIP, branch
`feat/gha-032-cloned-volumes`) was implemented headlessly. The
implementation differs from the RFC text in the points below. AGENTS.md §7:
deviations are not silent; they are proposed here, accepted by the owner,
then folded back into GHA-032. Points marked **owner-accepted** were decided
by the owner in conversation (2026-11-20); the rest are the implementer's
choices and **need acceptance**.

## Goal

GHA-032's text matches the shipped behavior, so the RFC stays authoritative.

## Scope: the amendments

All rows decided by the owner in conversation (2026-11-20) unless marked.

| # | RFC says | Implemented | Why | Status |
|---|---|---|---|---|
| 1 | `refs`, `protectedRef` are driver facts | Read from the GitHub REST API at job end (`GET /repos/{o}/{r}/actions/runs/{run}`, `GET .../branches/{b}`), only for rules whose other fields matched; fork/PR runs never match a ref rule; a failed lookup never promotes. App permissions *Actions: Read* (+ *Contents: Read* for `protectedRef`), checked at start. Verified against real GitHub with a read-only PAT (push to `main`/`dev`, `workflow_dispatch`, missing permission, unknown run). | Scale-set job messages carry no ref and no protection flag; `GITHUB_REF` is job-supplied. | accepted (Q8) |
| 2 | `uri`: "the daemon may create a loop-mounted image" | Opt-in `source.clone.image.{size,file,preallocate}`: the root phase creates a sparse btrfs image and loop-mounts it at `uri` (direct I/O, `discard=async`); `image.size` grows on config reload. Only backends that declare an image file system (`clonevol.Info.ImageFS`: btrfs) allow it. | Hosts have no spare disk (Q9). | accepted |
| 3 | zfs: "an old base lingers until its last clone is gone" | A new zfs base is an independent copy (`zfs send \| receive`); a replaced base still in use is retired and destroyed when its last clone ends; `refquota` caps base + growth. | A zfs clone pins its origin (found live). | accepted (Q10) |
| 4 | Backend "capabilities: can it enforce maxSize" | Both enforce it. btrfs counts what the runner **wrote** (simple quotas, `maxSize - base`), zfs what it **sees** (`refquota`): they differ only when a job deletes base data. btrfs full qgroups would match zfs but stalled other runners' writes up to 7.4 s for 3+ minutes after 40 clones were deleted (measured), so the difference is documented. | Measurement. | accepted ("agree re btrfs") |
| 5 | `source` union incl. `directory`; the volume is content-agnostic | **Generic cloned volumes**: any volume (not a predefined one) with `source.clone`, any name, any `mountPath`, any number per runner; mounted like every other volume (staging bind with its flags). Nothing in the setup knows the contents; the clone/disk-cap collision is a generic mount collision. `directory` stays the `hostPath` shorthand; `VolumeSource` takes a new type as a field. | Owner: "volumes' configuration should not be docker-specific". The first version had a predefined `volumes.docker` at a fixed path. | accepted |
| 6 | (not in RFC) | Volume-level `flags`: `ro`, `noexec`, `nosuid`, `nodev` (always allowed); `suid`, `dev` (need `unsafe: true`). Cloned volumes default to `nosuid,nodev`; nested Docker works with all, `noexec` included (measured). | Owner proposed `source.*.flags`; agreed on the volume level because flags describe the mount, not the source. | accepted |
| 7 | `gha-scaleset volume rollback <name>` | `-volume-rollback <volume> -profile <p>`; affects every volume and profile sharing the uri (said in the output). | Several cloned volumes per runner need the name. | accepted |
| 8 | `result: success` | `success`, `failure`, `cancelled`, `skipped` and aliases (`succeeded`, `successful`, `ok`, `failed`, `fail`, `failing`, `canceled`, ...); GitHub's values are normalized the same way. | GitHub sends `succeeded`. | accepted |
| 9 | Metrics `..._size_limit_bytes`, `..._clone_size_limit_bytes`, `..._fs_used_bytes`, `..._fs_free_bytes` | All four, with a `volume` label (and `layer` for the fs ones), plus `_fs_level_bytes{level}` and `_fs_below{level}`; `queue_length{reason="space"}`. | Close the gap (owner). | accepted |
| 10 | A free-space reserve, no value | Per file system the volume can fill (the pool; the host's for a sparse image): `slack` 1 GiB never used, `reserve` = min(5 GiB, 20%) on top of it, `warn` 20% on top of it; each configurable (`source.clone.space`, size or %). Below the reserve: no clone, no promotion, the profiles mounting the volume start no runner (jobs queue), others run; resume above 1.5 x the reserve; checked every 10 s. Replaces the empty-directory fallback. Found live: counted from zero, the reserve left only 1.4 GiB above the slack on a 12 GiB pool, so the levels are counted on top of the slack. | Owner. | accepted |
| 11 | (not in RFC) | btrfs: base sizes from `btrfs filesystem du` (cached per generation), not the qgroup. | Simple quotas don't count a snapshot's shared bytes (Q10). | accepted (Q10) |

Related, outside GHA-032 but done on the same branch: loop devices of
`internal/diskimg` (registry cache image, runner disks) use direct I/O and
an already attached device is switched online
([GHA-034](../backlog/GHA-034-loop-devices-direct-io.md)).

## Design notes

No code change: GHA-032's sections "Configuration", "`clone`", "Size
limits", "Metrics" and "Scope" get the implemented text; its
"Implementation notes" shrink to the history that isn't in the spec.

## Acceptance criteria

- [x] Owner accepts or rejects each row (2026-11-20: all accepted, rows
      5-10 as changed in conversation).
- [x] GHA-032's text updated with every accepted row; its examples load
      with the current schema (`TestExamplesValidateAgainstSchemaAndLoader`,
      `TestRefreshRuleExplicitAnchors`).
- [x] This ticket archived with a link to the GHA-032 commit.

## Validation

`config_test`: GHA-032's configuration block loads (explicit `^...$`
anchors included, `TestRefreshRuleExplicitAnchors`).

## Completion
- Commit/PR: branch `feat/gha-032-cloned-volumes`, the commit "generic
  cloned volumes, flags, free-space gate (GHA-032, GHA-033)"
- Date: 2026-11-20
- Notes: all rows accepted by the owner in conversation; folded into
  GHA-032 (Configuration, A cloned volume is a generic volume, flags,
  Size limits, Free space, Metrics, Scope).
