---
id: GHA-039
title: Repo volume on the btrfs clone pool, so cache restores into the work clone are reflinks
state: WIP
owner: "dit-darius"
priority: medium
depends: [GHA-032]
created: 2026-11-22
found-in: arx-messnenger on-prem runs r04-r06 (2026-11-22): the analyzer cache restore (1.1 GB) takes 46 s and the pub cache restore (1.3 GB) 17-40 s per job, both full copies
---

# GHA-039 — Repo volume on the clone pool (reflink restores)

## Context

A job restores its caches from the repo volume (`volumes.repo`, `$RUNNER_REPO_DIR`,
`/mnt/repo` in the runner) into its own work dir (`volumes.work` clone): pub cache 1.3 GB
(17-40 s), analyzer state 1.1 GB (46 s), Rust build 1 GB, in every job. The client script uses
`cp -a --reflink=auto`, but the repo volume lives on the host's ext4 (`/srv/gha/repos`) and the
work clone on the btrfs pool (`/data/gha/work`, a loop image): different file systems, so every
restore is a full copy, written to disk again (part of the ~1 TB/run).

Measured on node-a1 / node-a3 (2026-11-22):

- `cp --reflink=always` between two bind mounts of the *same* btrfs: 1 GiB in 2 ms, 0 bytes
  of new data.
- the same through Sysbox + the nested job container (`/mnt/repo` bind → `/github/home` on
  the work clone): 1 GiB in 328 ms (metadata only).
- ext4 → btrfs: "Invalid cross-device link" (no reflink).

## Goal

The repo volume's data lives on the same btrfs as the work clones, so restores are reflinks
(seconds, no data written), with no change to jobs or to the repo-volume semantics (per-repo
directory, ID-mapped attach, slots, eviction).

## Options

1. **hostPath inside the pool's uri** (`/data/gha/work/.repos`): rejected by config validation
   (`hostPath` must not contain/overlap a cloned volume's uri), and right so: the pool owns its
   top directory (active/latest/previous/clones/stage).
2. **A dedicated btrfs subvolume on the same pool, mounted beside it** (`/data/gha/repos` =
   `subvol=repos` of the work image). Same file system (reflinks work), separate mount point (no
   overlap with the pool's uri), the pool code never sees it. Needs: the subvolume created once,
   and mounted after the pool image is attached at every boot (the daemon attaches the image
   itself, so either the daemon mounts it too or a systemd unit does after it).
3. **First-class option** `volumes.repo.source: {pool: work}` in gha-scaleset: the daemon
   creates the subvolume on the named pool and mounts it at `hostPath` during its root phase,
   after `setupCloneImages`. Option 2, done by the daemon, validated and documented.

Chosen: **3**, with 2 as the measured prototype on the CI-HOSTS hosts first (host change H5,
undoable): prove the effect before adding config surface.

## Design (option 3)

- `volumes.<repo|workflow>.pool: <cloned volume name>`: the directory volume lives in subvolume
  `.vol-<name>` at the top of that cloned volume's file system, mounted at its `hostPath`
  (the overlap rule then holds: a different mount point). Only for btrfs pools.
- Root phase, after `setupCloneImages`: create the subvolume if missing (owner 1001:1001 0750),
  mount it (`subvol=.vol-<name>`, nosuid,nodev,noexec) at hostPath if not mounted.
- The pool code ignores names starting with `.vol-` (it never lists the top directory today;
  a test pins that).
- Free-space gate: the pool's free space now includes repo data; the existing levels apply.
- Migration: move existing data with `cp -a --reflink=never` once (documented), or start empty.

## Acceptance criteria

- [ ] H5 prototype: restores in the arx run are reflinks (pub/analyzer/rust restore < 5 s).
- [ ] Config option, root-phase mount, tests, README, example; gate green.
- [ ] Old configs unchanged.

## Completion
- Commit/PR:
- Date:
- Notes:
