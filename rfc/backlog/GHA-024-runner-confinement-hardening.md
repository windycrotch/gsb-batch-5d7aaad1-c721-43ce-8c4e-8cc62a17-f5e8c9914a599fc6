---
id: GHA-024
title: Hardening against deliberate escapes for runc and host runners (runner.confinement)
state: TODO
owner: ""
priority: low
depends: [GHA-017]
created: 2026-11-12
found-in: GHA-017 Resolution - moved out (accident protection shipped; deliberate escapes stated out of scope)
---

# GHA-024 — runner.confinement for runc and host runners

## Context

GHA-017 ships `runc` (confined container) and `host` (sandboxed process
tree) runners for trusted jobs. Both protect the host from accidents but
not from a job that deliberately uses `SYS_ADMIN` (no user namespace).

> **2026-11-12:** the user-namespace part moved to GHA-026 §5 (it needs
> GHA-026's root helper with `user:`). This ticket keeps seccomp,
> `noNewPrivileges` and systemd's `Protect*` hardening.

## Goal

Opt-in, per profile, root sets the minimum (profiles may only tighten):
`runner.confinement.seccomp` (a profile allowing dockerd/bwrap needs but not
e.g. `kexec_load`, `open_by_handle_at`, `bpf`), `noNewPrivileges`, and a
user namespace for `host` runners (rootless nested dockerd; AppArmor
`userns` allowance on Ubuntu).

## Acceptance criteria
- [ ] Options in the option table; schema/help/README; tests
- [ ] Live: dockerd, nested containers and bwrap still work per switch;
      escape attempts listed in GHA-017 §3 fail per switch
- [ ] What each switch adds over GHA-017's protection documented

## Completion
- Commit/PR:
- Date:
