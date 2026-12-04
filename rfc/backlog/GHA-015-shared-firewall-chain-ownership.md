---
id: GHA-015
title: Firewall chain of a shared runner network - one daemon must not silently rewrite another's rules
state: TODO
owner: ""
priority: high
depends: [GHA-009]
created: 2026-11-11
found-in: GHA-011 live check - a scratch daemon on bbb-invoices removed prod's registry cache rule
---

# GHA-015 — Shared firewall chain ownership

## Context

- The daemon writes the runner network's input chain (`GHA-CI-IN`, from
  `runner.network` = `gha-ci`) at every start, from its own config:
  internet + DNS, plus `hostPorts` (the registry cache listen port when
  `registryCache.enabled`) and `network.allow`.
- The chain is per network, not per daemon. A second daemon on the same
  network (another config, a test daemon, a second instance) replaces it
  with *its* view. On 2026-11-11 a scratch daemon without `registryCache`
  (GHA-011 probe) removed the `10.213.0.1:5500` rule; prod runners could
  not reach the registry cache for ~26 min (00:17-00:43) and pulled
  directly from upstream until prod's daemon restarted. Nothing logged a
  conflict; `-check` of the prod config reported the drift only when run.

- Same problem for the registry cache's runner tokens (found 2026-11-11,
  rfc GHA-021 live check): each daemon re-syncs the cache's token set every
  30 s with `PUT /runners` (replace), so a second daemon's runner tokens are
  dropped within 30 s; its runners then pull uncached (`unknownRunner`
  counter, 77 refusals in a 4-minute test). The DNS forwarder's client
  sync (`PUT /clients`) has the same shape. Fix together: per-daemon
  (owner-scoped) sync on both control sockets.

## Goal

A daemon never removes rules another daemon on the same network needs, and
drift is detected while running, not only at start.

## Options (to decide)

1. **Union, owner-tagged**: each daemon adds its rules with a comment tag
   (`-m comment --comment gha-scaleset:<owner>`) and only removes its own;
   the chain is the union. Stale owners cleaned when their state file /
   process is gone.
2. **Refuse**: at start, if the chain has rules this config wouldn't
   generate, refuse (or warn loudly) instead of overwriting; operator
   decides. Simple, but blocks legit config changes (needs `-force`).
3. **Separate networks per daemon** (document as a rule; scratch daemons
   use their own network). Cheapest, avoids the issue, doesn't detect it.

Plus in any case: a periodic check (every few minutes) that logs a WARN and
sets `gha_scaleset_firewall_drift 1` when the chain no longer matches.

## Acceptance criteria

- [ ] Decision among the options; implementation.
- [ ] Drift detection while running (log + metric).
- [ ] Test: two daemons on one network with different `hostPorts`; neither
      loses rules (or the second refuses, per decision).
- [ ] Probe scripts in docs/spikes use their own network or the same
      registry cache settings as prod (until fixed).

## Completion
- Commit/PR:
- Date:
- Notes:
