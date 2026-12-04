---
id: GHA-027
title: Registry-backed buildx cache - a writable cache-only registry provided by the runner host
state: TODO
owner: ""
priority: medium
depends: []
created: 2026-11-13
found-in: CI scripts in consumer repos persist buildx state on workflow volumes and flock it because every job gets a pristine dockerd (design discussion 2026-11-13)
---

# GHA-027 — Registry-backed buildx cache

## Context

Every job gets a dedicated sandbox with its own pristine `dockerd`. That is
the isolation we want, but it also means `docker buildx build` starts from
zero every job: no layer reuse between runs of the same workflow, full
rebuilds every time.

The current workaround (consumer repos): export buildx/buildkit state to a
persistent workflow volume and guard it with `flock`, because the same
workflow runs in several simultaneous instances (multiple PRs). That is
mutable shared state, so it needs locks, the locks serialize the builds, and
eviction/pruning becomes CI-script work. Infra management code leaks into CI
scripts.

### The model change

A shared filesystem cache is **mutable state**. A registry cache is
**content-addressed state**:

| | `type=local` dir on a volume | `type=registry` |
|---|---|---|
| concurrent jobs | must be locked (and then serialized) | safe by construction: blobs are immutable, only the `:cache` tag pointer races, a lost race = a stale pointer = cache miss |
| eviction | destructive, needs reachability care | always safe: a missing blob is a cache miss, never corruption |
| dedup | per-directory | automatic across jobs and repos (same layers = same blobs) |
| survives host reboot | with the volume | with the registry storage |

Jobs use it as:

```
docker buildx build \
  --cache-from type=registry,ref=ci-cache/<workflow>/build:cache \
  --cache-to   type=registry,ref=ci-cache/<workflow>/build:cache,mode=max \
  ...
```

`mode=max` exports all intermediate layers (including multi-stage build
stages); that is where the reuse win is. Cache manifests are not images: the
config media type is `application/vnd.buildkit.cacheconfig.v0` (buildkit
convention, not an OCI standard).

### Why a separate registry, and why not an existing one

- The **pull-through registry cache stays read-only**. Its invariant is
  "every blob is a copy of upstream, so eviction is always safe because
  anything can be refetched". A pushed cache blob has no upstream; mixing
  the two breaks that invariant, the transparency of the proxy, and its
  authz model (upstream delegation vs writer ACLs). Also, dockerd treats a
  `registry-mirror` as pull-only by design; `docker push` never goes to a
  mirror.
- **`registry:2`**: garbage collection is offline (stop, collect, start) and
  there is no watermark/LRU eviction — exactly the capability this store
  needs, missing.
- **zot**: single binary, online retention, but retention is tag/age-rule
  based; a single overwritten `:cache` tag accumulating blobs behind it is a
  poor fit (verify current zot retention capabilities before implementation;
  if it can express watermark eviction it becomes the fallback answer).

What we actually need is small: "regcache codebase, second instance,
`proxy=false`, push enabled" — same storage layout, same eviction knobs, same
per-runner token auth, plus the OCI distribution **upload** API. Cache-only
semantics remove the hard parts of registry engineering (GC correctness,
durability): everything in the store is disposable by definition.

This is host-side infrastructure, so it can be built and shipped in
gha-scaleset **before** the GHA-023 split lands and carried over to
`sandbox-hub` as part of its "caching layers" role.

## Goal

1. Workflow-level build cache: the Nth run of a workflow reuses layers from
   the previous runs, with **zero locking** and near-zero CI-side code
   (two buildx flags, no volume or flock management).
2. Concurrent jobs sharing one cache ref are safe and do not serialize.
3. The store is bounded: hub-managed eviction under watermarks, where
   deletion only ever costs a cache miss.
4. The cache is authorized like the rest: per-runner tokens, scoped to the
   `ci-cache/` namespace.

## Scope

**In:**
- a writable cache-only registry service (distribution-protocol subset:
  blob HEAD/GET, uploads, manifest PUT/GET/DELETE, tag listing; errors per
  spec), restricted to `ci-cache/*` namespaces
- watermark/LRU/age eviction for the cache store, safe under concurrent
  access
- per-runner token authz reusing the regcache mechanism (single-owner sync;
  see GHA-015 note)
- wiring in the runner image: a `docker-container` buildx builder created at
  startup, and the cache ref injected through the same env mechanism as the
  registry mirror / DNS settings
- media-type handling permissive for buildkit cache manifests; optional
  best-effort validation that normal image manifests are rejected under
  `ci-cache/` (misuse detection, not policy — `type=inline` cache is
  indistinguishable from a normal image, so the namespace is the policy)
- metrics, README, config schema entries, deploy unit
- verification probes: OCI distribution-spec conformance suite, parallel-job
  race probe, eviction probe, cold-vs-warm timings

**Out:**
- general-purpose registry features: referrers API, cross-repo mount
  (graceful fallback to plain upload is fine), ranged/resumable downloads
  beyond what the conformance suite requires, UI, replication
- pushing real images anywhere into this store (rejected by validation)
- per-workflow fairness quotas (stretch; note the design hook below)
- the GHA-023 split itself (this ticket must not depend on it)

## Design notes

### 1. Service shape

- Second instance of the regcache codebase behind the same port/adapters
  seams: `proxy=false`, `push=true`, own storage directory (quota separate
  from the pull-through cache), own listen socket.
- Deploy: `gha-buildcache.service` systemd unit + install script, like
  `gha-registry-cache.service`; runs rootless/dropped like the other
  services.
- Config block `buildCache.*` mirroring `registryCache.*` where it applies:
  `listen`, `dir`, `control`, `eviction.{strategy,highWater,lowWater,maxAge,
  sweepInterval}`, `staleOnError`. No `rules`/upstream anything.

### 2. Storage

- Blobs: plain files by digest (same layout as regcache).
- Manifests: stored by digest; tags as small ref files pointing at digests
  (tag overwrite = atomic rename, which is the only race in the system).
- Uploads: temp dir + final rename to the digest path (content-addressed, so
  an interrupted upload is garbage the sweeper removes; verify and follow
  what the conformance suite requires for chunked `PATCH` streams —
  containerd/buildkit pushers typically do POST → PATCH chunks → PUT commit,
  so streaming append must be supported).

### 3. Eviction

- The existing sweeper knobs run against the cache dir. Every blob is
  disposable, but **manifests and blobs must be swept consistently**:
  prefer manifest-age sweeping (delete old untagged manifests first, then
  unreferenced blobs), because it must be verified that buildkit treats a
  missing cache blob as a miss and not a hard failure of `--cache-from`. If
  it hard-fails, sweep manifests together with their blobs and never leave a
  manifest whose blob is gone.
- Optional stretch (design hook only): per-namespace accounting for
  fairness between workflows (`ci-cache/<workflowKey>/` is one dir).

### 4. Authz

- Per-runner tokens via the same mechanism the registry cache uses (runner
  registration syncs the token set; after GHA-023 the hub owns this).
- A token authorizes its own runner's sandboxes to pull and push under
  `ci-cache/*` only. Everything else — anonymous, other namespaces, the
  pull-through paths — is rejected.

### 5. Runner-side wiring

- Base image: once the private dockerd is up, the entrypoint creates a
  `docker-container` buildx builder (`docker buildx create --use`), required
  for the registry cache backend (the default `docker` driver supports only
  `type=inline`).
- Env: the cache ref for the workflow is injected through the existing
  env-injection mechanism (the exact variable name follows the established
  pattern for the mirror/DNS settings and is fixed in implementation).
- CI usage is then two flags, read from that env; no flock, no volumes, no
  prune scripts. Document `--cache-to type=inline` as the zero-extra-parts
  alternative for images pushed to a real registry (flows back through the
  pull-through cache on the next pull).

### 6. Metrics

`buildcache_pushes_total{result}`, `buildcache_pulls_total`, storage gauges
(bytes, blobs, manifests), `buildcache_evictions_total{reason}`, upload
errors. Same exposition endpoint pattern as the other services.

## Acceptance criteria

- [ ] The OCI distribution-spec **conformance suite** (push + pull profiles)
      passes against the service in CI.
- [ ] Parallel probe: two simultaneous buildx jobs using the same cache ref
      both succeed; the later one measurably reuses layers (buildkit output
      `CACHED` / timing), with no locking anywhere.
- [ ] Eviction probe: under an artificially small watermark the store
      shrinks and the next build degrades to a cache miss, not an error;
      manifest/blob sweep consistency is covered by a unit test.
- [ ] Authz test: valid runner token can push/pull under `ci-cache/`;
      anonymous, foreign-namespace and pull-through requests are rejected.
- [ ] A normal-image manifest under `ci-cache/` is rejected with a clear
      error (best-effort validation), and the behavior for buildkit cache
      media types is pinned by golden manifests.
- [ ] Runner image wiring: builder created at startup, env injected, a
      workflow in a consumer repo migrates to the two flags and drops its
      flock/volume cache scripts.
- [ ] Metrics, README, `buildCache.*` config schema entries, deploy unit and
      install script; `make gate` green; VERSION bumped (minor).

## Validation

- Unit tests: upload protocol edges (bad digest, interrupted upload, chunked
  append), tag rename race, sweeper consistency.
- Conformance suite as a CI job (needs a running instance: disposable
  environment per the gate rules).
- Live probe on bbb-invoices documented under
  `docs/spikes/buildcache-2026-11/`: parallel race, eviction behavior,
  cold-vs-warm build timings.

## Completion
- Commit/PR:
- Date:
- Notes:
