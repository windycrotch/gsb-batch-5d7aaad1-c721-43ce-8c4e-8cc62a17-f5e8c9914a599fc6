---
id: GHA-004
title: Preserve runner budget accounting across listener reconnects
state: DONE
owner: "netikras"
priority: high
depends: []
created: 2026-11-01
found-in: static lifecycle review of tools/gha-scaleset (listener retry, Shutdown, Adopt)
---

# GHA-004 — Preserve runner budget accounting across listener reconnects

## Context

The process-wide `scaler.Budget` outlives individual listener sessions, but
`runSession` creates a new Scaler on every retry. Its deferred `Shutdown(false)`
cancels watchers and deliberately preserves busy containers, without releasing
or transferring their budget entries. The next Scaler's `Adopt` calls
`Budget.Force()` for each surviving running container again.

Relevant code (paths relative to tools/gha-scaleset):
- `cmd/gha-scaleset/main.go`: `runAll` creates the shared budget; `runProfile`
  retries `runSession` with that same budget; `runSession` creates and adopts a
  new Scaler and defers Shutdown.
- `internal/scaler/scaler.go`: `Adopt` increments budget unconditionally for
  each running leftover; `Shutdown(false)` leaves busy runners accounted for.
- `internal/scaler/budget.go`: anonymous integer accounting cannot distinguish
  an existing container from a newly adopted one.

### Reproduction

Use the fake runtime/pool; no live Docker or GitHub access is needed.
1. Create shared Budget(limit=1), Scaler A, and one runner; mark it busy.
   Actual running containers=1, budget used=1.
2. Simulate listener failure by calling A.Shutdown(ctx, false). Keep the same
   runtime and budget, as runProfile does within one process.
3. Create Scaler B and call B.Adopt(ctx). Actual containers=1, budget used=2.
4. Let the adopted runner exit and finish cleanup. Actual containers=0,
   budget used=1; the next requested runner is deferred at the global cap.

Each retry while the runner remains alive can add another phantom slot. A full
process restart resets the integer, unlike a listener reconnect. A container
exiting between sessions also leaves its old reservation behind: Adopt removes
exited leftovers without balancing the previous session's reservation.

This is a code-path finding, not a reproduced production incident. No live
fault injection was performed during review.

## Goal

Each managed runner consumes exactly one reservation throughout listener
reconnects, and its reservation is released exactly once when it is gone.
Busy jobs survive reconnects without progressively reducing host capacity.

## Scope

In: budget ownership across session retries, adoption and watcher lifecycle;
regression tests. Out: new CI/runtime backends, cache policy, scheduling fairness.
Coordinate with GHA-005: failed removal must not release a live runner's slot.
Neither fix depends on the other being completed first.

## Design notes

Prefer keeping runner lifecycle state and its Scaler alive for the profile's
lifetime, reconnecting only the CI listener/session. Adoption would occur once
per profile lifecycle, not once per connection. Ensure housekeeping does not
attempt registrations through an unavailable session; resume on valid demand.

An alternative is process-wide accounting keyed by stable container identity,
with idempotent adoption and explicit ownership transfer. If chosen, account
also for containers that exit between sessions and for watcher handoff.

Do not merely reset the shared counter on a profile retry: other profiles have
live reservations. Releasing reservations while busy containers remain alive
also introduces an undercount window. Cancel and join session housekeeping
before replacing any lifecycle state; test concurrent watcher completion.

## Acceptance criteria

- [x] Repeated reconnects with one surviving busy runner never increment its
      budget usage beyond one reservation.
- [x] Runner exit during a session or between sessions releases its reservation
      exactly once; capacity becomes available again without process restart.
- [x] Reconnecting one profile does not reset or duplicate another's usage.
- [x] Busy jobs remain running across reconnects; watcher/housekeeping goroutines
      have explicit lifetimes and are not duplicated after retries.
- [x] Cold-start adoption still counts existing containers, including a count
      above a newly lowered cap; no additional starts until capacity permits.
- [x] Regression tests fail against the current implementation and pass with
      the fix; existing scaler tests remain green.

## Validation

Add deterministic fake-runtime regression cases for the reproduction, multiple
retries, exit between sessions, and two profiles sharing one budget. Assert both
actual containers and budget usage, not metrics alone. Run targeted tests and
`go test -race ./...` from tools/gha-scaleset in the normal development environment.
Live reconnect smoke testing, if needed, uses a disposable runner host/project.

## Completion
- Commit/PR: see `git log -- rfc/archive/GHA-004-preserve-budget-across-listener-reconnects.md` (gha-scaleset 0.2.1)
- Date: 2026-11-05
- Notes:
  - Reproduced before fixing with the ticket's steps (fake runtime, cap 1, one
    busy runner, three reconnects): budget used went 1 → 2 → 3 → 4 with one live
    container, and stayed at 3 after it exited. Not seen in production
    (bbb-invoices: 0 listener restarts since 0.2.0).
  - Chosen design (the ticket's preferred one): `runProfile` owns one Scaler for
    the profile's lifetime (Adopt once, housekeeping goroutine once, joined
    before Shutdown); only `pool.Run` (the CI session) is retried with backoff.
    `Scaler.SetOnline` gates reconcile while the session is down; Tick keeps
    enforcing timeouts and retrying removals.
  - Defence in depth: `Budget` is keyed by `<owner>/<runner name>`; Force,
    TryAcquire and Release are idempotent per key, so re-adoption or a double
    release can't change the count. Adopt skips already-tracked runners.
  - Tests: `cmd/gha-scaleset/reconnect_test.go` drives the real `runProfile`
    loop with a pool whose session drops three times while a job runs; against
    0.2.0 it fails with `containers=1 budget=4` (the reported bug), with the
    fix `1/1`, and the busy runner survives shutdown.
    `internal/scaler/lifecycle_test.go`: keyed budget, idempotent adopt incl.
    a second scaler, offline starts nothing, exit while offline releases once,
    two profiles sharing a budget, adoption above a lowered cap. Checked
    against 0.2.0 in a detached worktree: the adopt/offline cases fail there.
