---
id: GHA-010
title: Registry cache - per-image rules (TTL, pin, stale-on-error, timeouts), whole-image eviction
state: DONE
owner: "dit-darius"
priority: medium
depends: [GHA-007]
created: 2026-11-07
found-in: operator review of the registry cache (0.6.x): TTLs only global, eviction per object
---

# GHA-010 — Per-image rules for the registry cache

## Context

- Eviction settings (`registryCache.eviction.*`) and outage behaviour
  (`staleOnError`, `staleMaxAge`), `upstreamTimeout` apply to the whole
  cache. The only per-image setting is `eviction.exclude` (regexes on
  `<registry>/<repo>` never evicted).
- `maxAge` means two different things today: with `strategy: ttl` objects
  older than `maxAge` since they were **stored** are evicted (even if used
  every minute); with any strategy, layers no cached manifest references are
  dropped after `maxAge` since **last use**.
- The sweeper removes files from disk (not just from an index), but per
  object: a manifest can be evicted while its layers stay until a later
  sweep (they become "unreferenced" and wait another `maxAge`), and an
  above-high-water sweep can remove a layer while its manifest stays, so
  the next pull is only partially cached.
- The registry/repo an object belongs to is kept in memory only. After a
  restart objects are anonymous: `exclude` (and any per-image rule) can't
  match them until they are pulled again.
- The sweeper runs only every `sweepInterval`; a write refused by the hard
  cap doesn't trigger it, so new images pass through uncached until then.

## Goal

1. Ordered per-image rules that override the cache defaults for matching
   images, in the same structure as the defaults.
2. TTL = time since last use, for every strategy; distinct from pinning.
3. Images are evicted as a whole (manifest + its layers), layers shared
   with other cached images are kept.
4. Ownership survives restarts; the cap frees space promptly.

## Design

### Rules

```yaml
registryCache:
  # defaults (unchanged keys) for images no rule matches
  eviction: {strategy: lru, highWater: 90, lowWater: 75, sweepInterval: 5m, maxAge: 720h, exclude: [...]}
  staleOnError: true
  staleMaxAge: 168h
  upstreamTimeout: 30s
  rules:                       # first match on "<registry>/<repo>" wins
    - match: '^docker\.io/library/(alpine|busybox|ubuntu)$'
      eviction: {pin: true}
    - match: '^ghcr\.io/bigbadbyte/.*-pr-'
      eviction: {maxAge: 24h}
    - match: '^ghcr\.io/bigbadbyte/'
      staleOnError: false
      upstreamTimeout: 10s
    - match: '^docker\.io/huge/ml-image$'
      cache: false
```

Per rule (each optional; unset = the cache default):

| Key | Meaning |
|---|---|
| `match` | required; Go regexp on `<registry>/<repo>` (registry normalised, e.g. `docker.io/library/busybox`) |
| `eviction.maxAge` | TTL since last use for this image |
| `eviction.pin` | never evicted: no TTL, not when the cache is full |
| `staleOnError`, `staleMaxAge` | outage behaviour for this image |
| `upstreamTimeout` | manifest check timeout for this image |
| `cache` | `false`: pass through, never stored (default true) |

Only these keys; `strategy`, `highWater`, `lowWater`, `sweepInterval`,
`limit`, `cap` are cache-wide (a sweep is one pass over the whole store).
`eviction.exclude` stays and is shorthand for a leading `{match, eviction:
{pin: true}}` rule per entry. Durations accept Go syntax plus a `d` suffix
(`7d`).

### TTL and pin

- `maxAge` counts from **last use** (pull, including stale serving during an
  outage), for every strategy. `strategy` (`lru`, `oldest`, `ttl`) only orders
  evictions above `highWater`; `ttl` = no size-based eviction at all (only
  TTLs), as before.
- `pin`: never evicted, by TTL or size. The hard cap still holds: when pinned
  data fills the cache, new images pass through uncached. Startup refuses
  pinned data above the limit; it warns above 50 % of it; gauge
  `gha_scaleset_registry_cache_pinned_bytes`.
- TTL expired + `staleOnError: true`: the image is deleted, so there is
  nothing to serve; an outage then fails as for an uncached image. The
  effective outage window is min(`maxAge` since last use, `staleMaxAge` since
  the last successful check). A rule with `staleMaxAge > maxAge` logs a
  warning.

### Whole-image eviction

- An image = a cached manifest (or index) with everything it references
  (child manifests, config, layers), transitively.
- Eviction decides per image (TTL from its last use = the newest last use of
  its objects; size order by the image's last use / stored time) and removes
  the image's objects that no other remaining image references.
- A shared object follows the most protective rule among the images that
  use it: pinned > longest `maxAge`.
- Orphan objects (no cached manifest references them, e.g. after a crash)
  keep the default `maxAge` rule.

### Ownership persisted

`<dir>/meta.json`: digest → repos + last use, written atomically at most
once a minute when something changed, after sweeps that removed objects, and
on shutdown; loaded at start (the recorded last use wins over file mtimes). Objects missing from it (caches
from before this change) get only the defaults until pulled again.

### Prompt space

A write refused by the hard cap triggers a sweep (at most one in flight,
rate-limited to one per 10 s), instead of waiting for `sweepInterval`.

### Metrics

- `gha_scaleset_registry_cache_evicted_by_reason_total{reason="ttl|full|orphan"}`,
  `..._evicted_bytes_by_reason_total{reason}` (the unlabelled totals stay).
- `gha_scaleset_registry_cache_rule_bytes{rule="<index>:<match>"}`: bytes
  held per rule (defaults: `rule="default"`), `..._pinned_bytes`.

## Acceptance criteria

- [x] `registryCache.rules` in config, schema, flags/env (YAML-only is fine
      for a list of objects; `-print-config` shows them), validation
      (regex compiles, `match` required, unknown keys refused).
- [x] `exclude` = pin rules; existing configs unchanged in behaviour except
      `maxAge` semantics under `strategy: ttl` (documented).
- [x] Per-image `staleOnError`, `staleMaxAge`, `upstreamTimeout`, `cache: false`
      honoured on the request path.
- [x] Whole-image eviction with shared-layer protection; tests: TTL per
      rule, pin under size pressure, shared layer kept, orphan GC, `7d`.
- [x] Ownership survives restart (test).
- [x] Sweep on hard-cap refusal (test).
- [x] Metrics above; README, example 12, `99-advanced.yaml`.
- [x] Deployed on bbb-invoices; live check that a rule's TTL removes an
      image's files from disk and a pinned image survives a full sweep.

## Completion
- Commit/PR: see `git log -- rfc/archive/GHA-010-registry-cache-per-image-rules.md` (gha-scaleset 0.7.0)
- Date: 2026-11-07
- Notes:
  - Rules on the CLI/env are a JSON list (`--registryCache.rules='[...]'`);
    durations accept a `d` unit everywhere (`7d`, `1d12h`).
  - Eviction rewritten around images (`internal/regcache/evict.go`): image =
    root manifest/index + transitive children present in the store; TTL per
    image from its newest use; objects shared with a remaining image are
    kept; loose objects (no image) count as single-object images under size
    pressure and as orphans for TTL. The sweeper reads manifests without
    touching them (else every sweep would reset all TTLs).
  - Live check on bbb-invoices with a scratch cache and real Docker Hub
    pulls ([script](../../docs/spikes/registry-cache-rules-2026-11/rulestest.sh),
    [results](../../docs/spikes/registry-cache-rules-2026-11/results-bbb-invoices-2026-11-07.txt)):
    `cache: false` stored nothing; a 20 s rule TTL deleted busybox's manifest
    and layers from disk in one sweep (7 objects, 2.1 MiB) after a cache
    restart (meta persisted); with the limit cut to 1 MiB the unpinned image
    was evicted whole while the `exclude` and `pin` images stayed.
