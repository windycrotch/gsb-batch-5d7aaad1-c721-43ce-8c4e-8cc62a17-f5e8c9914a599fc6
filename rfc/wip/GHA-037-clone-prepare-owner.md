---
id: GHA-037
title: Cloned volumes — `owner` prepare step (no root-owned files in a base)
state: WIP
owner: "dit-darius"
priority: high
depends: [GHA-032]
created: 2026-11-21
found-in: arx-messnenger on-prem run 44907476304 (2026-11-21): `Fast checks` failed in the iOS Podfile.lock guard, "not a git work tree"
---

# GHA-037 — `owner` prepare step for cloned volumes

## Context

The `work` cloned volume (`/home/runner/_work`) on the CI-HOSTS hosts took its base
from a finished `container:` job. A job container runs as root (GitHub's container
jobs do), so the checkout it left behind — `_work/<repo>/<repo>` and its `.git` — is
root-owned: 30 654 and 33 151 root-owned files in the bases of two hosts.

Every runner then clones that base. A non-container job on the same volume (the
runner user, uid 1001) gets a root-owned checkout: `actions/checkout` copes (it adds
`safe.directory` to its temporary HOME), but any later `git` without that entry
refuses the repository ("detected dubious ownership"), so a script that checks
`git rev-parse --is-inside-work-tree` fails (arx-messnenger `fast-checks`, the iOS
Podfile.lock guard). Worse, files the runner user cannot write (root-owned, 0644)
break a later `git clean`/checkout outright.

The example config already warns about it ("Files a `container:` job writes as root
stay root-owned in the base"), but there is no remedy short of a `files` delete of
the whole checkout, which throws away the warm checkout the volume is for.

## Goal

A prepare step that gives every file in the prepared copy one owner before it becomes
the base, so any later job (container or not) can use and rewrite it.

## Scope

- New prepare step type `owner` with `uid` and `gid` (and optional `paths`: anchored
  patterns relative to the volume; empty = everything). Runs on the stage copy, never
  on the runner's own clone, like `files`.
- Prepare steps become a registry of step types (`files`, `owner`): adding a type is a
  new type + registration, no edit in the pool (DEVELOPMENT.md §2.3). Steps run in
  config order.
- Schema, `-h` (if any), README, example 19 and the arx-like example config updated;
  tests check schema/docs agree.
- Symlinks are not followed (lchown); special files are left alone.

## Design notes

- `owner` is applied with `os.Lchown` during a `WalkDir` of the stage copy. On btrfs the
  stage copy is a snapshot, so this rewrites metadata of the changed inodes only (no
  data copy). Cost measured on a ~30k-file checkout: see Validation.
- The step does not chmod: mode bits stay as the job left them. A root-owned 0644 file
  becomes runner-owned 0644, writable by its owner.
- Ordering: `files` deletes first, then `owner`, if the config says so; nothing is
  reordered behind the user's back.

## Acceptance criteria

- [x] `prepare: [{type: owner, uid: 1001, gid: 1001}]` makes every file of the staged
      base owned by 1001:1001; the runner's clone is untouched.
- [x] `paths` limits it; invalid uid/gid/pattern fail config validation.
- [x] Prepare steps are a registry; `files` keeps working unchanged (old configs load).
- [x] Schema + README + example updated; gate green.
- [ ] Live: arx-messnenger `fast-checks` passes on a host whose `work` base came from a
      container job.

## Validation

- Unit: `TestPromotePrepareOwner`, `TestPromotePrepareError`, `TestStepRegistry`,
  `TestClonePrepareOwner`, the validation table (owner without ids, negative id, bad
  pattern, a field of the other type).
- Live (2026-11-21, node-a1): the step on a btrfs snapshot of the real `work` base
  (38 621 entries, 33 104 root-owned): **217 ms**, 0 root-owned after; the active base
  unchanged.

## Completion
- Commit/PR:
- Date:
- Notes:
