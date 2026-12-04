---
id: GHA-002
title: Pluggable CI drivers (GitLab, Bitbucket, Jenkins, ...) with version pinning
state: TODO
owner: ""
priority: low
depends: []
created: 2026-10-30
found-in: design discussion — reuse the Docker+Sysbox runner host for other CI systems
---

# GHA-002 — Pluggable CI drivers

## Context

`tools/gha-scaleset` is a generic "ephemeral, isolated runner host" (Docker +
Sysbox containers, profiles with server-wide limits, managed/extra volumes,
metrics) with one CI front end: GitHub Actions runner scale sets. The same host
could serve GitLab, Bitbucket Pipelines or Jenkins jobs.

Foundation already in place (2026-10-30, uncommitted at the time of writing):

| Piece | Where | Driver-neutral? |
|---|---|---|
| `ci.Driver`, `ci.Pool`, `ci.Event`, `ci.Job`, `ci.Registration`, registry | `internal/ci` | yes |
| GitHub driver (scale set, JIT registration, sessions, label sync) | `internal/driver/github` | GitHub only |
| Scaler (demand → containers, budget, timeouts, per-job volumes, metrics) | `internal/scaler` consumes `ci.Event` via `ci.Pool` | yes |
| Container runtime, volumes, staging, platform checks | `internal/runtime`, `internal/config` | yes |
| `driver:` option (per profile; enum = compiled-in drivers) | config/schema/help | yes |
| Runner image contract label `io.bbb.gha-scaleset.contract=github/v1`, checked at preflight | `image/Dockerfile`, `runtime.CheckContract` | yes |

The scaler's tests drive it through the GitHub driver's real event conversion
(`github.ToEvent`) against a fake `ci.Pool`, so a new driver only has to produce
equivalent `ci.Event`s.

## Goal

Adding a CI system = a new `internal/driver/<name>` package + a runner image
implementing its contract, with no changes to scaler, runtime, volumes, metrics
or profile handling; and every driver/agent version pinned and reproducible.

## Scope

In: the contract, config shape, versioning/pinning, image layout, and a first
second driver (recommended: GitLab) to prove the abstraction.
Out: implementing all drivers; container engines/runtimes and macOS VMs (GHA-003).

## Design notes

### 1. How each CI system maps onto `ci.Pool`

(From vendor documentation as known at writing time — verify against current
docs before implementing each driver.)

| | GitHub Actions | GitLab CI | Bitbucket Pipelines (self-hosted) | Jenkins |
|---|---|---|---|---|
| Demand signal (`Event.Demand`) | scale set message statistics (push, long-poll) | none pushed; poll the jobs API for pending jobs matching the runner's tags, or keep N `gitlab-runner` workers polling | none pushed; runner polls; demand via API (limited) | queue API (`/queue/api/json`) per label |
| Single-use registration (`Register`) | JIT config (one job, then gone) | runner authentication token (`glrt-…`) + `--max-builds 1` style one-shot worker | runner UUID + OAuth credentials per runner (created via API/UI) | inbound agent with JNLP secret per agent name |
| Job claim (`Accept`) | AcquireJobs | implicit (runner requests a job) | implicit | implicit (agent connects, Jenkins assigns) |
| Job events (`Started`/`Completed`) | in messages | not pushed: infer from the one-shot worker exiting; job id from runner logs/API | infer from runner process exit | build listeners via API polling / agent disconnect |
| Routing | labels on scale set | runner tags (+ protected/untagged flags) | runner labels | node labels |
| Agent in image | actions runner | `gitlab-runner` (shell executor inside the container; nested docker via the container's own dockerd) | Bitbucket runner (Java) | `agent.jar` (JRE) |

Consequences for the contract:
- `Event.Demand` stays, but a driver may emit it from its own polling loop
  (GitLab/Jenkins) instead of a server push. A `MinPollInterval` per driver
  guards API rate limits.
- `Started`/`Completed` may be synthesized from container exit + driver API
  lookup. The scaler already removes containers on exit (`watch`), so drivers
  without lifecycle events still work; only per-job volumes (need owner/repo
  at job start) and job metrics are degraded. Add `Capabilities` to `ci.Driver`:
  `{JobEvents, JobIdentity, Accept}`; config rejects `volumes.repo`/`workflow`
  for drivers without `JobIdentity`, the same way platform capabilities do today.
- `ci.Job.WorkflowRef` format is driver-specific; `runtime.WorkflowKey` becomes a
  driver method (`WorkflowKey(Job) ([]string, error)`), GitLab: `.gitlab-ci.yml`
  path + pipeline source, Jenkins: job full name.

### 2. Config shape (backwards compatible)

Keep the current flat keys for what is driver-neutral or GitHub-today; add a
per-driver section for driver-only settings. `app`/`token` stay as the GitHub
credentials (no breaking change); other drivers get their own blocks:

```yaml
driver: gitlab            # per profile; default github
url: https://gitlab.example.com
name: bbb-ci              # pool name (GitHub: scale set; GitLab: runner description prefix)
labels: [docker, linux]   # routing labels/tags; default stays [self-hosted, linux, x64] for github only
gitlab:
  token: glrt-…           # or tokenFile
  version: 18.5.1         # gitlab-runner version; must match the image (see §3)
  runUntagged: false
  locked: true
```

- Each driver registers its option keys (`<driver>.*`) into the option table via
  a hook, so flags/env/schema/help/advanced-example tests cover them automatically.
- Profile rules unchanged: driver sections are free overrides; `driver` itself
  is a free override (one server can mix GitHub and GitLab profiles).
- Defaults that are GitHub-specific (labels `self-hosted,linux,x64`, runner image)
  become per-driver defaults.

### 3. Versioning and pinning

Three things carry versions; all are pinned and checked together:

| Artifact | Pinned by | Check |
|---|---|---|
| gha-scaleset binary | `tools/gha-scaleset/VERSION`, release tag | — |
| Driver protocol / client library (e.g. `actions/scaleset v0.5.0`, GitLab API v4) | `go.mod` | compiled in; reported in `build_info` |
| Agent inside the runner image (actions runner 2.338.1, gitlab-runner 18.x, agent.jar for Jenkins LTS x) | image build args, one image per driver | image labels `io.bbb.gha-scaleset.contract=<driver>/v<N>` and `io.bbb.gha-scaleset.agent-version=<v>`; driver declares the supported agent range and refuses others at preflight |

- Images: `ghcr.io/bigbadbyte/lib-devops/gha-runner-<driver>:<tool version>`
  (multi-arch), built by the same release workflow from `image/<driver>/`;
  `gha-runner` stays as an alias of `gha-runner-github` for compatibility.
- `contract` version bumps only when the env/entrypoint interface between daemon
  and image changes (e.g. how registration is passed). Old images keep working
  until their contract is dropped; the README lists supported contracts.
- Agents that self-update (actions runner, Jenkins agent) run with updates
  disabled; the image is the only source of agent versions.
- Optional per-profile override `<driver>.version` to pin an agent version the
  driver supports when a CI server requires an older agent (GitLab runner ↔
  server version skew).

### 4. Image layout

```
image/
  base/            dockerd + tini + entrypoint lib (shared)
  github/          FROM base, actions runner, contract github/v1
  gitlab/          FROM base, gitlab-runner + one-shot wrapper, contract gitlab/v1
```
The shared entrypoint starts the private dockerd and the job-started volume hook,
then execs the driver agent with the registration env.

### 5. Metrics and naming

- Add `driver` label to per-profile metrics (cardinality: drivers × profiles).
- The tool name: keep `gha-scaleset` until a second driver ships; then consider a
  neutral name with `gha-scaleset` kept as an alias binary/symlink (separate ticket).

## Acceptance criteria

- [ ] `ci.Driver` gains `Capabilities()`; config rejects features a profile's
      driver can't support (per-job volumes, job metrics) with explicit errors.
- [ ] Driver option keys registered by drivers, covered by schema/help/tests.
- [ ] Per-driver defaults (labels, image).
- [ ] Image split into `base` + `github`; agent-version label; preflight checks
      contract + agent version range; release builds per-driver multi-arch images.
- [ ] `WorkflowKey` moved into drivers.
- [ ] One additional driver (GitLab) implemented end to end with a fake GitLab
      API in tests and one live smoke run; README driver matrix.
- [ ] VERSION bumped (minor).

## Validation

- Existing scaler tests unchanged and green (they already run through
  `github.ToEvent` + fake pool).
- New driver: unit tests against an HTTP fake of the CI API; a live test job on
  a scratch project; mixed GitHub + GitLab profiles on one host sharing the
  server-wide `maxRunners`.

## Completion
- Commit/PR:
- Date:
- Notes:
