---
id: GHA-031
title: Registry and user labels on registry cache request metrics
state: TODO
owner: ""
priority: medium
depends: []
created: 2026-11-17
found-in: operating bbb-invoices / unus-ztna-runner-linux-1 - "which registries/users were served from cache" can't be answered from metrics, only by grepping the cache log
---

# GHA-031 — Registry and user labels on registry cache request metrics

## Context

The registry cache (`internal/regcache`) exposes only **global** counters
through its control socket `/stats` and the Prometheus collector
(`internal/metrics/regcache.go`, rfc GHA-007): `manifestHits/Misses`,
`blobHits/Misses`, `bytesFromCache/bytesUpstream`, `refused`,
`unknownRunner`, etc. None of them carry a `registry` or `user` dimension.

The only per-image series today is `registry_cache_rule_bytes{rule}` — the
*storage bytes held per GHA-010 rule as of the last sweep*, not request
counts, and keyed by rule pattern rather than registry or credential.

The cache already knows both facts at request time:

- `pr.reg` — the normalized upstream registry host
  (`internal/regcache/regcache.go`, e.g. `ghcr.io`, `docker.io`,
  `<acct>.dkr.ecr.<region>.amazonaws.com`).
- `Runners.auth(token, reg)` returns the authenticator and an `anonymous`
  flag; the authenticated username is `Creds.Username`
  (`internal/regcache/runners.go`). For GHA-030, "manifest authorized after
  credentials arrived" is only a **log line**, not a counter.

So "which non-anonymous registries/users were cache-served, and how much"
can only be answered by grepping structured logs, not from metrics.

## Goal

Expose cache request activity broken down by **registry** and **user**, so an
operator can see per-registry and per-credential cache hit/miss ratios and
bytes served, without unbounded cardinality and without forcing the label on
anyone who doesn't want the username in metrics.

## Scope

**In:**
- new labeled Prometheus series for cache requests: manifest and blob
  hit/miss counts, and bytes served from cache vs upstream, labelled by
  `registry` and (optionally) `user`.
- additive `/stats` keys carrying these, parsed by the collector.
- a config toggle for the `user` label (default on, per owner request) and a
  cardinality guard.
- docs (README metrics section) and the `/stats` contract note.

**Out:**
- changing or removing the existing global counters (kept, unchanged, so
  current dashboards keep working).
- per-`repo`/per-tag labels (unbounded cardinality — explicitly rejected).
- labelling eviction/storage series (already per-rule).

## Design notes

### 1. Labels and cardinality

- **`registry`**: the normalized host. Bounded by `registryCache` /
  `runner.registries` configuration — a handful of values. Safe.
- **`user`**: the username whose relayed credentials authorized the pull
  (`Creds.Username`); **`anonymous`** for public/anonymous pulls. Bounded by
  the set of distinct GitHub logins that push to this host — dozens at most,
  and they are human identities, not per-job values. Safe in practice.
  - **Guard:** a configurable cap on the number of distinct `user` values
    tracked (default e.g. 200); once reached, further new users fold into a
    single `user="other"` bucket so a malformed or hostile username cannot
    explode the series count. The cap counts only accepted logins.
  - **Privacy:** the username is a GitHub login, mildly identifying and
    already present in logs. It is exposed to anyone who scrapes `/metrics`.
    A config switch disables the `user` label (registry-only) for operators
    who don't want it.

### 2. Which series get labels

New series (names chosen to read as request flow, not to collide with the
existing totals):

| New series | Type | Labels |
|---|---|---|
| `registry_cache_manifest_requests_total` | counter | `registry`, `user`, `result="hit\|miss"` |
| `registry_cache_blob_requests_total` | counter | `registry`, `user`, `result="hit\|miss"` |
| `registry_cache_transfer_bytes_total` | counter | `registry`, `user`, `source="cache\|upstream"` |

The existing unlabeled totals (`manifest_hits_total`, …) stay as the sums, so
existing dashboards are untouched; the labeled series are additive.

`refused` and `unknownRunner` stay global for now (the user/registry is not
reliably known at an early refusal); a follow-up may add `registry` to
`refused` only.

### 3. Recording point

- Compute a small `source{registry, user}` once per request, next to the
  existing `auth, anonymous := g.runners.auth(...)` call: `user` =
  `Creds.Username` when not anonymous, else `anonymous`. Thread it to the
  hit/miss and byte Add sites (`manifestBody`, the blob serve/stream paths in
  `internal/regcache/regcache.go`).
- `Stats` gains a mutex-guarded `map[source]*srcCounters`. The hot path takes
  a short lock or uses a sharded/atomic-per-entry structure; request rates
  are modest (per image layer), so a map + mutex is acceptable — benchmark to
  confirm it doesn't regress throughput.

### 4. `/stats` and collector (keep the GHA-007 contract additive)

- `Stats.Labeled()` already returns a flat `map[string]int64` for
  `evicted:*` / `ruleBytes:*`. Add keys with a two-label encoding that the
  consuming registry hosts and usernames can't contain, e.g.
  `mreq|<registry>|<user>|<result>`, `breq|…`, `xfer|<registry>|<user>|<source>`
  (`|` appears in neither a registry host nor a GitHub login).
- The collector (`internal/metrics/regcache.go`) gains cases for these
  prefixes, splits the key, and emits the labeled `*_total` series. Unknown
  keys are still ignored, so an old collector against a new cache (or vice
  versa) degrades cleanly.
- `/stats` is a versioned interface (GHA-007); this is an additive change —
  note it in the docs and bump the tool version (minor).

### 5. Config

Under `registryCache.metrics` (new block):

```yaml
registryCache:
  metrics:
    perSource: true     # emit the registry/user-labelled series (default true)
    userLabel: true     # include the `user` label; false = registry only
    maxUsers: 200       # distinct-user cap before folding into user="other"
```

Defaults chosen so the feature is on with the `user` label per the owner's
request, while leaving an off switch and a cardinality cap. Schema, `-h`,
`-print-config` and the advanced example updated (the gate checks these).

## Acceptance criteria

- [ ] `registry_cache_manifest_requests_total`,
      `registry_cache_blob_requests_total`,
      `registry_cache_transfer_bytes_total` exposed with `registry` + `user`
      (+ `result`/`source`) labels; their sums match the existing global
      counters (test).
- [ ] `user="anonymous"` for public/anonymous pulls; the relayed username for
      authenticated pulls (unit test through `Runners.auth`).
- [ ] `userLabel: false` drops the `user` label; `maxUsers` cap folds extra
      users into `user="other"` (test).
- [ ] `/stats` carries the new keys; the collector emits the series; unknown
      keys ignored by both sides (contract test, both directions).
- [ ] Global counters unchanged; existing dashboards unaffected.
- [ ] README metrics section + `/stats` contract note updated; schema in
      sync; `make gate` green; VERSION bumped (minor).

## Validation

- Unit tests in `internal/regcache` (labeled counters, anonymous vs named,
  cap) and `internal/metrics` (collector parsing, label emission).
- A microbenchmark on the manifest/blob hot path to confirm the per-source
  accounting doesn't regress throughput.
- Live: on bbb-invoices, pull a public and a private image and confirm
  `registry_cache_manifest_requests_total{registry="ghcr.io",user="…"}` and
  the `user="anonymous"` series move as expected.

## Completion
- Commit/PR:
- Date:
- Notes:
