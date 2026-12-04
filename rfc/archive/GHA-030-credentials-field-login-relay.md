---
id: GHA-030
title: Relay container:/services: credentials: logins to the registry cache so private job images are cached
state: DONE
owner: "dit-darius"
priority: medium
depends: []
created: 2026-11-16
found-in: colleague's CI job with a private ghcr.io `container:` image + `credentials:` (hoster-b-1, 0.15.0) - works but pulls every layer from GHCR directly; same behavior verified on 0.15.1
---

# GHA-030 — Relay `credentials:` logins to the registry cache

## Context

The registry cache has two distinct mechanisms, and only one of them has a
gap:

| Piece | Status |
|---|---|
| **Verification:** for a private manifest, HEAD upstream with the runner's own credentials; serve cached content only if upstream accepts (`internal/regcache/doc.go`, `regcache.go`) | implemented and live-verified |
| **Delivery:** how the cache learns a runner's credentials (`docker-credential-gha watch`, GHA-021) | implemented for the runner's `~/.docker/config.json` and the job-home config (`_work/_temp/_github_home/.docker/config.json`); **not for the workflow `credentials:` field** |

For `container:` / `services:` with `credentials:`, the actions runner
performs the login itself, in its **own temporary Docker config**, which the
watcher does not cover. The cache then has no credentials to verify, refuses
(correctly — unverified private serving would leak images across jobs), and
dockerd falls back to GHCR directly with the runner's valid login.

Evidence (`docs/spikes/docker-logins-2026-11/results-bbb-invoices-2026-11-11.md`,
run on 0.15.1): the `credentials-field` probe job succeeded but caused all 32
cache refusals of that run; the image was pulled directly from GHCR. GHA-021
recorded this as a known limitation, not a design rejection.

**Impact:** every job using a private `container:` or `services:` image
re-downloads it from GHCR on every run — latency and rate-limit exposure,
zero cache benefit. Reported by a colleague; confirmed on bbb-invoices.

**Not a version issue:** 0.15.0 and 0.15.1 behave identically here. Do not
tell users an upgrade fixes it.

Unrelated ticket, for orientation: GHA-028 is about the *daemon* pulling the
runner image with credentials, not about job-container logins.

## Goal

A private image referenced by `container:` or `services:` with
`credentials:` is pulled **through the registry cache**, with the same
per-runner upstream verification as every other private pull — no weakening
of the authorization invariant, no behavior change for any other login path.

## Scope

**In:**
- locating the actions runner's temporary `credentials:` config reliably
- extending the login relay to cover it (login, re-login, removal)
- handling the login→pull race (below)
- `container:` and `services:` cases
- probe coverage proving cache hits instead of refusals; README limitation
  removed

**Out:**
- dind inside a job (never uses the cache, by design)
- a job's custom `DOCKER_CONFIG` elsewhere, or job-configured credential
  helpers (stay documented as not relayed)
- changes to the verification mechanism itself
- GHA-023 split concerns (the relay stays with the sandbox/hub side there,
  unchanged)

## Design notes

### 1. Discovery: where the temporary config lives (first task)

**Found (2026-11-16, actions/runner v2.338.1 source, the version pinned in
`image/Dockerfile`):** `src/Runner.Worker/ContainerOperationProvider.cs`,
`StartContainerAsync` → `ContainerRegistryLogin`:

```csharp
var configLocation = Path.Combine(HostContext.GetDirectory(WellKnownDirectory.Temp), $".docker_{Guid.NewGuid()}");
// docker --config <dir> login (3 retries) → docker --config <dir> pull (3 retries)
// → ContainerRegistryLogout: Directory.Delete(configLocation, recursive: true)
```

So the temporary config is **`_work/_temp/.docker_<GUID>/config.json`**, one
per `container:`/`services:` image, alive from login until just after the
pull (deleted before `docker create`). `WellKnownDirectory.Temp` is the
runner's `_work/_temp`. Implemented as a glob watch on that pattern; a layout
change (no such dirs) relays nothing, i.e. today's direct-pull behavior.

### 2. Relay extension (implemented)

- `watchTemp` (`cmd/docker-credential-gha/watch.go`): every `watchInterval`
  (200 ms) globs `_work/_temp/.docker_*/config.json` and relays the **union**
  of all temp-config logins as one set: a config deleted after its
  container's pull drops its logins only when no other temp config provides
  them. This fixes the A/B race where the job image's logout could wipe the
  service image's fresh login for the same registry (see Findings).
- **The watcher runs as root** with `HOME=/home/runner` (entrypoint): job
  containers write their Docker configs as root (0600), which the runner
  user cannot read — the container-job login was never relayed before this
  (see Findings). The watcher only reads configs and relays them; dockerd
  runs as root in the sandbox anyway.
- Started from `watchAll`, so the entrypoint change is one line. No such
  dirs = no relaying (fail-safe).

### 3. The login→pull race (implemented: cache-side grace)

The runner logs in and pulls **immediately**, so even the 200 ms relay can
lose. Both mitigations from the options were used:

- **Delivery:** the glob watch relays within ~200 ms (option a).
- **Cache-side grace (option b):** in `resolve` (`internal/regcache/
  regcache.go`), when upstream denies a manifest while the request was
  anonymous (401/403), `Runners.waitCreds` waits up to `CredsGrace`
  (default 3 s; `Options`, negative disables) for credentials for that
  registry to arrive, then retries the HEAD with them. Only anonymous
  private pulls ever wait — public pulls and refusals of unknown runners
  are untouched. The `upstreamReq` is passed by pointer so the manifest
  body fetch uses the credentials that succeeded, and blob grants work as
  before. A genuinely unauthenticated private pull is refused after the
  grace, with the same status and counters as before.

### 4. Security

- Verification semantics are untouched: no credentials → refuse, exactly as
  today. This ticket only adds one more *delivery* path.
- Never cache-and-serve private content without upstream acceptance.
- Relayed credentials are held only in the cache's per-runner state and are
  dropped when the runner is removed (existing lifecycle).

## Findings from live debugging (2026-11-16, bbb-invoices)

The first implementation (0.18.0) still showed refusals in the live probe.
Debugging with an instrumented cache (token-keyed debug logs) plus manual
watchers inside live sandboxes isolated two root causes:

1. **EACCES on the job-home config.** The `container:` job's `docker login`
   writes `_work/_temp/_github_home/.docker/config.json` **as root inside
   the job container** (0600 root:root). The runner-user watcher could never
   read it (`readLogins` failed silently), so the container-job's private
   pull was *always* anonymous → refused → direct. The ~32 refusals per
   probe run were mostly this, and the same misattribution exists in the
   GHA-021 run-2 results doc (which blamed only `credentials-field`). A
   manual watcher run **as root** relayed the same file immediately.
   Fix: the watcher runs as root with `HOME=/home/runner`.
2. **A/B deletion race in the temp-config relay.** The actions runner
   deletes each `.docker_<GUID>` config right after its container's pull.
   The job image's delete could be relayed *after* the service image's fresh
   POST for the same registry, wiping it — and the service config was never
   re-POSTed (file unchanged), so its pull went anonymous → refused. Whether
   it fired depended on tick alignment, explaining the intermittent
   `credentials-field` failures. Fix: union aggregation (§2).

Evidence that the mechanism itself works: in the instrumented run the
`credentials-field` sandbox relayed both temp configs and both images were
authorized (`anon=false`) through the cache.

## Acceptance criteria

- [x] Temporary-config location documented in this RFC (source + empirical
      probe), with the runner version it applies to.
- [x] Watcher relays the `credentials:` login and its removal; fail-safe on
      absent/changed layout; unit tests for create/change/delete.
      (`TestWatchTempCredentialsField`)
- [x] The race is measured and the chosen mitigation implemented.
      (glob watch ~200 ms + `CredsGrace` 3 s cache-side;
      `TestPrivateManifestWaitsForRelayedCreds`, `TestPrivateManifestGraceExpires`)
- [x] Probe (`probe-logins.yaml`, `credentials-field` job) on
      bbb-invoices: **zero cache refusals for that job**, manifest/blob hits
      > 0 for its private image, and a second run served from cache
      (repeat-pull check after `rmi` equivalent for job images).
      (three consecutive clean runs on 0.18.5, see results doc)
- [x] New probe case: `services:` with a private image + `credentials:`,
      same expectations. (in the workflow since 0.18.0; green in all 3 runs)
- [x] All previously covered login paths still pass the probe (no
      regression in the other cases).
- [x] README login table updated (limitation removed, race behavior noted),
      GHA-021 cross-referenced; `make gate` green; VERSION bumped (minor).

## Validation

- Unit tests for the new watch path and relay lifecycle.
- Live probe on bbb-invoices (allowed), comparing cache counters before and
  after, with results recorded under
  `docs/spikes/docker-logins-2026-11/`.
- Upgrade note for the other hosts (unus-ztna-runner-linux-1 still pending
  its runner-image bump): only after this lands does `credentials:` caching
  exist anywhere.

## Completion
- Commit/PR: 0.18.0–0.18.5 on main (714f473, fc9167c, 42a0681, 1ae328b,
  bed6068, c953be1); tag `gha-scaleset-v0.18.5`.
- Date: 2026-11-16
- Notes: three consecutive clean probe runs on bbb-invoices (zero refusals,
  all checks green). Root causes fixed along the way: root-written
  job-home config (watcher now root), deletion races (one union of all
  watched configs). Results:
  `tools/gha-scaleset/docs/spikes/docker-logins-2026-11/results-bbb-invoices-2026-11-16.md`.
  Deployed on bbb-invoices (binary + `gha-runner:0.18.5`). Other hosts need
  the same upgrade for `credentials:` caching to exist there.
