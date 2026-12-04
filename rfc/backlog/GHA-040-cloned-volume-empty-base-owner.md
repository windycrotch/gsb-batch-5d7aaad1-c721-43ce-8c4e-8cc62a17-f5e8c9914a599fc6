---
id: GHA-040
title: A cloned volume with no base gives runners a root-owned dir they can't write
state: TODO
owner: ""
priority: medium
depends: [GHA-032, GHA-037]
created: 2026-11-23
found-in: CI-HOSTS ci-host-3, 2026-11-23 (arx run 45262210908, every job on that host failed before step 1)
---

# GHA-040 — Empty cloned volume: runner-writable, as without the volume

## Context

A cloned volume (rfc GHA-032) with no `active` base yet gives each runner an empty clone. The
README says runners then "start empty, as without the volume". They don't: on btrfs the empty
clone is a fresh `btrfs subvolume create`, owned `root:root` mode 0755
(`internal/clonevol/btrfs.go` `Snapshot("", dst)`; zfs likewise). Mounted at
`/home/runner/_work`, the runner user (uid 1001) can't create `_work/_temp`, and GitHub fails the
job before its first step, with no step log.

Without the volume Docker creates the mount point from the image, owned by the runner user. So
"no base yet" is currently worse than "no volume": a fresh install, a base an operator removed,
or a `-volume-rollback` with no `previous` breaks every job on the host.

Found on ci-host-3: the `work` base was removed (it held a bad smoke-test checkout), and run
45262210908 failed all 22 jobs that host took. Putting a base back fixed it.

## Goal

An empty clone behaves like the directory the runner would have without the volume: writable by
the runner's user. Nothing changes when a base exists.

## Design (proposal)

- The volume config already says who owns its contents: the `owner` prepare step
  (`{type: owner, uid, gid}`, rfc GHA-037). When there is no base, apply the same uid/gid (and
  mode 0755) to the new empty clone. Without an `owner` step, use the runner's user from the
  runtime (sysbox: the image's runner uid, ID-mapped) so it matches "no volume".
- Do it in the pool (`Pool.Clone`, `src == ""` path), backend-neutral: a chown/chmod of the
  clone root after `Snapshot`, not a new backend method.
- Log once per volume: "no base yet: runners get an empty <volume> owned by uid:gid".

## Acceptance criteria

- [ ] Unit test: no base + `owner` step → the empty clone is owned by that uid/gid; with a
      base → unchanged (clone of the base, owner untouched).
- [ ] Unit test: no base, no `owner` step → owned by the runtime's runner uid.
- [ ] Live: remove the `work` base on a test host; a job runs (checkout works) and its
      successful finish seeds a new base.
- [ ] README: the "absent at first" row says who owns the empty clone.

## Completion
- Commit/PR:
- Date:
- Notes:
