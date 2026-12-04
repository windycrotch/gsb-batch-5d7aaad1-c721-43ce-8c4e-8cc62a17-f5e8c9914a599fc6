---
id: GHA-041
title: Advertise to GitHub the capacity the host can really admit, so a full host stops taking jobs
state: DONE
owner: "dit-darius"
priority: high
depends: [GHA-011]
created: 2026-11-27
found-in: arx-messnenger on-prem tuning 2026-11-24 (r20-r26): jobs queued up to ~10 min on a host refusing them ("no room for the runner's min") while another host of the same labels had room
---

# GHA-041 — Advertise admittable capacity

## Context

GitHub's broker assigns a job to a scale set while that scale set reports free capacity. The
scale set reports it on every long-poll in `X-ScaleSetMaxCapacity` (the `actions/scaleset`
listener sends `maxRunners`). gha-scaleset sets that once, from `maxRunners`, and never changes
it. Admission (rfc GHA-011) then decides per runner whether its `resources.min` fits on the host.

So a host whose memory is fully booked still tells GitHub "I can take `maxRunners` more". GitHub
keeps assigning jobs to it; they wait there ("no room for the runner's min, deferring") while
another host with the same labels sits idle: an assigned job is never handed back. Measured on
the arx gate: up to 55 min of queueing per run, one run with 9 mem-large runners on one host and
5 on another (r26).

## Goal

A scale set advertises only what its host can run now. GitHub then sends the rest to the other
scale sets of the same labels. Off by default; no change for hosts that don't enable it.

## Design

`runner.resources.advertise: admittable` (default `max`, today's behaviour), per profile.

Before every long-poll, the listener's capacity (`Listener.SetMaxRunners`) is set to

    advertised = min(maxRunners, committed + fits)

- `committed`: this profile's runners (starting, idle or busy) plus jobs GitHub has given it that
  no runner has started yet (the target the scaler is working towards). Never advertised below
  what it already holds: GitHub would only see the scale set as over capacity.
- `fits`: how many more of this profile's `min` the ledger could still book now: allocatable
  minus every booking on the host, divided per resource by `min`, the smallest of them; 0 while
  a waiting claim of another profile would be starved by it (rfc GHA-011's no-starvation rule:
  the room it waits for is not on offer). A profile without a `min` has no admission: it keeps
  advertising `maxRunners`.

The ledger already holds exactly this state (rfc GHA-011), so admission and what we ask GitHub
for come from one source.

**Shared room.** All profiles of a host see the same free room. Each advertises what fits for
itself, so the sum may exceed the room (two tiers may each be told "one more fits"). That is the
honest per-profile answer and keeps idle capacity reachable; the over-assignment it allows is
bounded by one poll per profile and lands in admission's queue exactly as today. A stricter split
(share the room between profiles) is a follow-up if measurements show it matters.

**Timing.** The value is recomputed when a runner is booked or released and at every event and
tick, and read by the listener when its next poll starts. A poll lasts up to ~50 s, so the value
GitHub acts on can be one poll old: over-assignment is bounded, not zero.

**Seam (GHA-023).** The scaler computes a neutral number ("how many runners this pool should be
offered"); the CI driver decides how to tell its CI system (github: `SetMaxRunners`). Drivers that
cannot advertise ignore it.

## What it does not change

Admission, priorities and the no-starvation rule. Accepting/assigning jobs, retirement. A job
GitHub already assigned is never returned (there is no API for it).

## Acceptance criteria

- [x] `advertise: admittable` lowers the advertised capacity as the host fills and raises it as
      runners go; never below `committed`, never above `maxRunners` (unit tests with fakes).
- [x] A profile without `min`, or with `advertise: max`, advertises `maxRunners` (unchanged).
- [x] A waiting claim of another profile is not offered away (fits = 0 while it waits).
- [x] The github driver sends the value on the next poll (test with a fake listener).
- [x] Metric `gha_scaleset_advertised_capacity{profile}`; README, schema, `-h`, example; gate green.
- [x] Live: two hosts, one full: the overflow goes to the other host (probe on a throwaway label).
      Probe 2026-11-27, ci-host-4/5, scale set `capacity-probe` (3 runners fit per host, 12 jobs):
      run 46002841117 (ci-host-4 admittable, ci-host-5 max): GitHub gave the admittable host 3
      jobs, the max host 9 (6 waited there, 2 refused starts), three batches there; run
      46007125970 (both admittable): 3 + 3, the next 6 only as room freed (+200 s), **0 refused
      starts**, two batches, 388 s. GitHub honours the advertised capacity.

## Completion
- Commit/PR: branch `gha-041-capacity-advertising` (da5063d, b69fc27), merged to main; tag
  `gha-scaleset-v0.23.0`.
- Date: 2026-11-27
- Notes: opt-in, not enabled on any production host yet (hosts are Marius's since the
  2026-11-27 cutover). Follow-up idea: split a host's free room between its profiles if the
  per-profile over-offer (each sees all free room) shows up in practice.
