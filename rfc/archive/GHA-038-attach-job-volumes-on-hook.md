---
id: GHA-038
title: Attach per-job volumes when the job-started hook asks, not on GitHub's JobStarted message (~45 s per job)
state: DONE
owner: "dit-darius"
priority: high
depends: [GHA-035]
created: 2026-11-21
found-in: arx-messnenger on-prem runs r01/r02 (2026-11-21): "Set up runner" 45 s in every one of 62 jobs (p50 45 s, p90 47 s) = 43 runner-minutes per run, 9 % of all runner time
---

# GHA-038 — Attach per-job volumes on the hook's request

## Context

Every job on a runner with per-job volumes (`volumes.repo`, `volumes.workflow`) spends
~45 s in "Set up runner": the in-image job-started hook (`image/job-started.sh`) waits for
the volumes, which the daemon attaches when it processes GitHub's **JobStarted** message.

Measured (arx-messnenger r01/r02, three hosts, 0.21.2/0.21.3):

- the attach itself: `volume_attach_seconds{phase="mount"}` ~1 ms, `{phase="scheduled"}`
  ~0.04 ms (GHA-035 already moved it off the event loop);
- the wait is **GitHub's delivery**: the scale set long-polls the message queue (50 s
  cycle). A JobStarted message is delivered at the start of the *next* poll, never during
  the current one: in the daemon log every `job started` comes ~0.1 s after a new
  `Getting next message`, and the runner had been assigned the job ~50 s earlier
  (`runner started` → `job started` p50 51 s, max 54 s);
- so a job waits for a full poll cycle (~45-50 s), every time, on every host.

GHA-035 removed the daemon-side queueing; the remaining wait is the message, not us.

## Goal

The hook gets its volumes within ~1 s of asking, independent of GitHub's message timing.
Correctness unchanged: a job never runs on the wrong repo's volume, and never without its
volumes.

## Design (agreed with the owner 2026-11-23)

Discussion: early attach must not tie the engine to GitHub (GHA-023: the hub never sees
CI-specific formats; job identity comes from the adapter/driver). It must not let a job pick
another repo's data, nor create overlapping execution.

### Measured: can a job spoof the identity?

Run 45139487996 (lib-devops, bbb-ci, 2026-11-23): `GITHUB_REPOSITORY`, `GITHUB_RUN_ID`,
`GITHUB_WORKFLOW_REF` set in `env:` at workflow, job and step level, and written to `GITHUB_ENV`
by a step. Every step still saw the real values (`bigbadbyte/lib-devops`, the real run id and
workflow ref). The runner sets these defaults itself; a workflow cannot override them. The
job-started hook runs before any step, so nothing of the job has run when it reports.

### Flow

1. **Hook (image, CI-neutral):** after `job_hook`, it runs an optional agent identity script
   (`/usr/local/lib/gha-agent/job-identity`, provided per CI agent; for the actions runner it
   prints `GITHUB_REPOSITORY` and `GITHUB_RUN_ID`) and appends its output as one mark line,
   `job_claim <unix> <owner/repo> <run id>`, to `/run/gha-phases`, the file the daemon already
   reads. No script / empty output: no claim, today's behaviour.
2. **Daemon, claim watch:** while a runner is up, has repo-volume attaches configured, is not
   attached yet and has no JobStarted yet, the daemon reads `/run/gha-phases` every
   `claimPoll` (500 ms). It parses `job_claim`.
3. **Verify against the driver's jobs, never the claim alone.** The scaler keeps the jobs GitHub
   gave this pool, JobAvailable (accepted) **and JobAssigned** (amendment 1): owner, repo, run id,
   workflow ref. A claim is accepted only if **such a job, not yet started, has the same
   owner/repo and run id**. That *job's* owner/repo/workflow ref are used for the attach, not the
   claim's text. No match → no early attach (wait for JobStarted, as today); counted.
4. **Early attach: the repo volume; the workflow volume when it is certain** (amendment 2). A
   claim names the run, not the job, so the workflow volume is attached early only if **every**
   waiting job of that run in this pool has the same workflow; otherwise (a reusable workflow in
   the run, say) it waits for JobStarted, as before.
5. **Confirm on JobStarted** for that runner:
   - same owner/repo (and, if attached early, same workflow) → nothing to do (those attaches are
     skipped as done);
   - different → **kill the runner** (the job fails, logged + `volume_early_attach_total{result="mismatch"}`);
   - JobStarted not within `claimDeadline` (2 min) of the early attach → kill the runner.
6. **Neutral seam (GHA-023):** the scaler gets a `ci.Identity{Owner, Repository, RunID}` from the
   claim and asks a `ci.OfferMatcher` (implemented by the github driver) to match it; the hook and
   the scaler contain nothing GitHub-specific. When the tool splits, the matcher moves to the
   adapter and the hub receives the neutral identity (`PUT /v1/sandboxes/{h}/job`).

### Amendments (found in the live trial on ci-host-3, 2026-11-23)

1. **JobAssigned.** On a scale set GitHub assigns most jobs directly (JobAssigned) instead of
   offering them (JobAvailable): a whole arx run carried 0 JobAvailable and 21 JobAssigned, so a
   book of accepted offers only never matched. The driver passes JobAssigned on as
   `ci.Event.Assigned`; it is booked like an accepted offer.
2. **Workflow volume early too.** With only the repo volume early, the hook still waited for the
   workflow volume, i.e. for JobStarted: no gain (smoke run 45246630344 attempt 1: 45-48 s on 7
   of 7 jobs). With the workflow volume off on that host (attempt 2): 0.1-0.5 s on 7 of 7. The
   design's reason to keep it late (two jobs of one run could get the wrong workflow) is handled
   by step 4's rule instead: early only when the run's waiting jobs have one workflow, and the
   start message must confirm it.
3. **Reading the claim.** The docker backend read `/run/gha-phases` with the archive API, which
   sysbox-runc refuses on these runners ("mkdirat …: directory not empty", every read). It now
   falls back to `/proc/<pid>/root`, confined with `openat2(RESOLVE_IN_ROOT)`.

A ~2 min smoke workflow (arx branch `aops-112-runner-smoke`: one job per tier, so the pools are
quiet; a reusable workflow in the same run; optional 30-job burst) checks each job's volumes are
its own and how long the hook waited for them.

### What it does not change

Scaling, job acceptance, assignment and retirement stay on the long-poll; a claim only adds an
earlier mount of the same repo directory the job would get anyway. One runner per job, one job per
runner (JIT): no overlapping execution. Repo volumes are already shared by concurrent jobs of one
repo on a host; nothing new is shared.

## Acceptance criteria

- [x] Spoofing measured: `GITHUB_*` cannot be overridden by the workflow (run 45139487996).
- [x] With the new image + daemon, "Set up runner" on a volume job is < 5 s p90 (smoke workflow,
      then one arx gate run). Smoke 45246630344 attempt 3: 0.06-0.52 s (7/7); arx r18
      45267728381 on ci-host-3: p50 0 s, p90 1 s (25 jobs), run green; other hosts 45-46 s.
- [x] A claim with no matching offer: no early attach; a JobStarted that contradicts the early
      attach (repo or workflow), or none within the deadline: runner killed; a run with two
      workflows: workflow volume waits (unit tests with fakes).
- [x] Old images (no claim) and runners without repo volumes: unchanged (JobStarted path).
- [x] Metrics: `volume_early_attach_total{result}` (attached, no_offer, mismatch, expired,
      confirmed) and `volume_attach_seconds{phase="claimed"}` (claim → attached).
- [x] README updated (no config change, so no example change); gate green.

## Completion
- Commit/PR: branch `gha-038-early-attach` (fc1bf08, 0276593, 192efe2, 25da9b6, 62d976c,
  eb6ed40, 928890a, b56f962), merged in a877c15; tag `gha-scaleset-v0.22.0`.
- Date: 2026-11-23
- Notes: deployed on the three CI-HOSTS hosts (H6). arx r19 (45278170600): "Set up runner" p50 0 s,
  p90 1 s on every host, 62 jobs, ~0.1 runner-min (was ~42); early attaches 70, all confirmed.
  Follow-up: GHA-040 (a cloned volume with no base gives runners a dir they can't write).
