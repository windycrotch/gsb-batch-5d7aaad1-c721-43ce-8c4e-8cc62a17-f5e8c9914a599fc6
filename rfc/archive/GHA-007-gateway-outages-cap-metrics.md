---
id: GHA-007
title: Registry gateway hardening - serve public images during upstream outages, exact cap, metrics in the daemon's /metrics
state: DONE
owner: "dit-darius"
priority: high
depends: []
created: 2026-11-06
found-in: review of the deployed 0.3.0 gateway (rfc GHA-006); probes against internal/gateway
---

# GHA-007 — Gateway: outages, exact cap, metrics

## Context

Probes against the deployed gateway (0.3.0, rfc GHA-006):

1. **Upstream outage makes things worse.** After a successful pull, with the
   upstream registry unreachable, the same pull through the gateway returns
   **502** even though the image is fully cached: every pull checks the tag
   upstream and there is no fallback. Without the gateway Docker would also
   fail, but the point of a cache is to cover this.
2. **Hard cap leaks.** `Evictor.Room` is asked per chunk only while a new
   object is still allowed; a single large blob, and several concurrent
   downloads, can each start under the limit and finish above it (probe:
   limit 1000 B, one 5000 B blob → 5000 B stored). The disk-image cap
   (`gateway.storage.image`) exists but is not enabled on bbb-invoices.
3. **`gateway.anonymous`** (shared Docker Hub credentials for anonymous pulls)
   is unnecessary: anonymous pulls work, the cache already cuts Hub traffic.
   Decision: remove it.
4. **Gateway metrics are not in `/metrics`.** The daemon's `/metrics`
   (127.0.0.1:9464) has runner/job series only; gateway counters are only on
   its control socket (`/stats`).

## Goal

The cache keeps public-image jobs running through registry outages, never
grows past its limit, and is observable through the existing `/metrics`.

## Design

### 1. "Public" marker and stale-on-error

- When the gateway fetches a manifest upstream **with no credentials** and
  gets 200, the cached entry is marked `public` (persisted next to the object,
  survives restarts). One anonymous success is proof; credentialed fetches
  never set it.
- **Stale-on-error**: if the upstream manifest check fails with a transport
  error, timeout or 5xx (never on 401/403/404, those are decisions), serve
  the cached manifest for that tag if
  - the entry is `public` and was revalidated within `gateway.staleMaxAge`
    (default 7d), or
  - this runner (token) already pulled that tag successfully earlier.
- The tag → digest mapping of the last successful check is persisted per
  registry/repo/tag (needed: a cached manifest is keyed by digest).
- Logged per occurrence (rate-limited) and counted
  (`gateway_stale_served_total{registry}`).
- Config: `gateway.staleOnError: true` (default), `gateway.staleMaxAge: 168h`.

### 2. Exact cap

- Reservations: a download reserves its expected size (manifest/descriptor
  size) before writing; `Room` accounts for used + reserved.
- A blob writer stops storing (keeps streaming to the client) the moment its
  object would cross the limit, not only at the next object.
- With `cap: hard` the disk image (`gateway.storage.image`) becomes the
  default physical guarantee (created in the root setup phase, GHA-009); the
  logical cap stays so a full image never produces failed writes or partial
  objects.

### 3. Remove `gateway.anonymous`

Option, schema, code path (`Options.Anonymous`), README and the
`99-advanced.yaml` example. Runners without credentials pull anonymously.

### 4. One `/metrics`

- The daemon's `/metrics` also returns gateway series, fetched from the
  control socket on each scrape (timeout 2s; on failure
  `gateway_up 0` and the rest omitted).
- Segment selection: `/metrics?segments=core,go,gateway,runners` (comma
  list, default all). Prometheus scrape configs pass it via `params:`.
- Gateway series: requests by registry/kind/result, cache hits/misses/bytes,
  upstream requests by method/status, refused, unknown runner, stale served,
  not stored, storage used/limit/reserved, evictions, objects.

## Acceptance criteria

- [x] `public` marker set only by anonymous 200s, persisted, tested.
- [x] Stale-on-error: outage test (upstream closed) serves cached public
      images and images this runner pulled before; never on 401/403/404;
      never for private entries to other runners; max age honoured.
- [x] Exact cap: single oversize blob and N concurrent downloads never exceed
      the limit (tests); hard cap with image documented as default.
- [x] `gateway.anonymous` removed (schema, docs, examples).
- [x] `/metrics` includes gateway series; `segments` parameter; tests.
- [x] README updated; VERSION 0.3.2.

## Validation

Unit tests with fake registries (outage = closed server; 5xx; 401), race;
live check on bbb-invoices: stop outbound to a registry for the gateway user
(iptables owner match) and pull a cached public image.

## Completion
- Commit/PR: see `git log -- rfc/archive/GHA-007-gateway-outages-cap-metrics.md` (gha-scaleset 0.3.2)
- Date: 2026-11-06
- Notes:
  - Public marker + tag index in `internal/gateway/tags.go` (`tags.json` in
    the cache dir); stale-on-error in `Gateway.staleDigest`: only transport
    errors/timeouts/5xx, public digests to anyone, private ones only to a
    runner token that resolved the tag before; `staleMaxAge` from the last
    successful check. Evicted digests are forgotten.
  - Live outage test on bbb-invoices
    ([script](../../docs/spikes/registry-gateway-2026-11/outagetest.sh),
    [results](../../docs/spikes/registry-gateway-2026-11/outagetest-results-bbb-invoices-2026-11-06.txt)):
    outbound https blocked for the scratch gateway's uid only; cached public
    ghcr image served to the runner that pulled it and to one that never
    did; an uncached tag got 502; normal path after the outage.
  - Exact cap: per-chunk reservations in the store (`used + reserved <=
    limit`), committed atomically; tests for one oversize blob and 8
    concurrent writers (exactly two 400 B blobs of a 1000 B cap stored).
    The physical cap (disk image created by the daemon) moved to GHA-009.
  - `gateway.anonymous` removed (config, schema, example, code).
  - `/metrics?segments=core,go,gateway`; the gateway segment is collected
    from the control socket per scrape (`gha_scaleset_gateway_up`).

## Follow-up (0.6.0, 2026-11-07)

- The plan said "disk image as default for the hard cap"; 0.3.2 only made
  the logical cap exact and the image stayed opt-in (`storage.image`), so
  bbb-invoices ran `cap: hard` on a plain directory (operator noticed).
  Fixed in 0.6.0: `cap: hard` defaults to `<dir>.img`, loop-mounted by the
  unit's root `ExecStartPre` (`gha-scaleset registry-cache-storage`, Go,
  syscall loop setup; replaces `gateway-storage.sh`); existing plain-dir
  caches are moved into the image; `storage.image: none` opts out. Live
  check: [script](../../docs/spikes/registry-cache-image-2026-11/storagetest.sh),
  [results](../../docs/spikes/registry-cache-image-2026-11/storagetest-results-bbb-invoices-2026-11-07.txt) (11/11).
- Renamed "registry gateway" to **registry cache** everywhere (config
  `registryCache:`, unit/user `gha-registry-cache`, metrics
  `gha_scaleset_registry_cache_*`); old config/flag/env names accepted
  until 0.7.0 with a warning; runners of older images keep working (both
  env names set, old token label read).

