---
id: GHA-005
title: Retain and retry failed runner removals before releasing capacity
state: DONE
owner: "netikras"
priority: high
depends: []
created: 2026-11-01
found-in: static lifecycle review of tools/gha-scaleset internal/scaler/scaler.go retire
---

# GHA-005 — Retain and retry failed runner removals before releasing capacity

## Context

`internal/scaler/scaler.go:retire` currently deletes the runner from its map and
calls `Budget.Release()` before calling Runtime.Remove. If Remove fails, it
only logs a warning, then releases volume slots, potentially revokes an idle
registration, and records a successful removal. The runner has already been
forgotten, so subsequent retire calls cannot retry its removal.

Docker.Remove can fail on inspect/remove API errors or daemon unavailability,
leaving a container running. Its NotFound handling already returns success,
so a genuinely absent container is distinguishable from an unresolved error.

### Reproduction

Use a fake Runtime wrapper whose Remove returns an injected error without
stopping/deleting the container. No live Docker or GitHub access is needed.
1. Start one runner with profile/global maxRunners=1 and nonzero demand.
2. Trigger retirement via lifetime timeout while the container is still running.
3. Make Remove fail. Observe Scaler.Count()=0 and Budget.Used()=0 while the
   runtime still contains one running runner. Volume release is attempted and
   the runner-removed metric/log reports success despite the error.
4. Reconcile with continuing demand: another runner can start, exceeding the
   configured live-container limit. The old runner is not tracked for retry.

If its existing watcher eventually observes exit, retire is a no-op because the
map entry is gone; failed container deletion is still not retried. A process
restart may rediscover the leftover, but normal housekeeping should recover.

This is a code-path finding, not a reproduced production incident. No live
fault injection was performed during review.

## Goal

An unresolved removal cannot silently free capacity, forget a running runner,
or dismantle its job-volume mounts. Transient removal failures recover through
bounded retries without requiring a daemon restart.

## Scope

In: retirement state transitions, removal retries, capacity accounting, volume
cleanup ordering, shutdown/adoption interactions and regression tests.
Out: unrelated runtime/config changes. Coordinate with GHA-004's accounting
invariants; either ticket can be implemented independently.

## Design notes

Keep an explicit retiring/pending-removal state (or equivalent) until removal
succeeds or the runtime confirms absence. Serialize competing requests from
job completion, timeout, watcher and shutdown; do not hold the runner-map mutex
across Docker API calls. A naive reorder alone is insufficient: concurrent
retire calls must not remove/release twice or clean up each other's slots.

Conservatively retain capacity while removal outcome is unknown. Only after
confirmed removal/absence perform slot detachment and registration cleanup;
retain retryable cleanup state if those operations themselves fail. If a design
releases compute capacity after independently confirmed process exit, document
and test the separate pending-container and pending-mount cleanup bookkeeping.

Use bounded API contexts and periodic retry/backoff so cleanup cannot hang the
whole profile indefinitely. Failed cleanup must remain discoverable across
shutdown/restart. Preserve Docker.Remove's owner-label checks and idempotent
NotFound success. Record removed-success metrics only for confirmed removals;
errors should remain visible through logs (and metrics if appropriate).

## Acceptance criteria

- [x] Remove failure leaves the runner tracked as pending removal and still
      consumes capacity while its execution state is uncertain or running.
- [x] Reconcile cannot start a replacement above the configured cap due to a
      failed removal; unrelated profiles continue to function.
- [x] No volume slot is detached/released while its runner may still be using it.
- [x] A later successful removal or confirmed absence completes retirement,
      releases capacity exactly once, and cleans up slots/registration state.
- [x] Concurrent completion/timeout/watcher/shutdown requests are idempotent;
      retries cannot double-release budget or duplicate successful-removal metrics.
- [x] Pending removals recover after transient errors and remain discoverable
      across shutdown/restart; cleanup errors do not become false success logs.
- [x] Tests cover persistent failure, failure then recovery, NotFound, concurrent
      retirement and a maxRunners=1 replacement attempt.

## Validation

Add failure injection to the fake Runtime (or wrap it in scaler tests) and
record fake-mounter calls. Assert runtime contents, Scaler state, budget usage,
slot-cleanup ordering and successful-removal metric counts. Regression tests
must fail against the current implementation. Run targeted tests and
`go test -race ./...` from tools/gha-scaleset in the normal development environment.
No fault injection on production runner containers is required.

## Completion
- Commit/PR: see `git log -- rfc/archive/GHA-005-retry-failed-runner-removal-before-releasing-capacity.md` (gha-scaleset 0.2.1)
- Date: 2026-11-05
- Notes:
  - Reproduced before fixing with the ticket's steps (cap 1, lifetime timeout,
    Remove failing): 2 containers running, 1 tracked, budget 1. Not seen in
    production (0 "remove runner container failed" since 0.2.0).
  - `retire` is two-phase: mark `retiring` (one attempt in flight, concurrent
    calls are no-ops), Remove with a bounded context (`RemoveTimeout`, 30s)
    outside the map lock, then either forget + release budget slot + volume
    slots + revoke (never-busy) + count metric, or mark `pending` with backoff
    (`RemoveRetry` 10s doubling to 5m). Tick retries due removals first.
    Pending/retiring runners count toward `maxRunners` and are skipped by
    timeouts. Docker.Remove's NotFound → success and owner-label check are
    unchanged.
  - Shutdown also retries pending ones; anything still failing keeps its
    container and labels, and the next start's Adopt finds it (exited
    leftovers now go through the same retire path, so a failing leftover
    removal is tracked and retried instead of dropped).
  - New metrics: `runner_remove_failures_total`, `runners_pending_removal`;
    `runners_removed_total` counts confirmed removals only. README documents
    the behaviour and an alert.
  - Tests: maxRunners=1 replacement blocked; failure → backoff → recovery,
    released exactly once; volume slots kept until confirmed removal; vanished
    container; four concurrent retire callers → one attempt; pending removal
    across restart; failing leftover at Adopt. All fail against 0.2.0 except
    the vanished-container and concurrency cases (which old code also passed).
