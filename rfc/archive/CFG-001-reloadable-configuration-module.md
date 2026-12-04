---
id: CFG-001
title: Reusable Go configuration module (layered, reloadable, observable, remote sources)
state: DONE
owner: "dit-darius"
priority: medium
depends: []
created: 2026-11-16
found-in: owner request 2026-11-16 (GHA-029 discussion: config consulted by key, reloaded in-process, reusable in other projects)
---

# CFG-001 — Reusable Go configuration module

> **Accepted by the owner 2026-11-16** (see "Decisions"). Built from the
> owner's design in the GHA-029 discussion. Implementation waits for the
> owner's go-ahead.

## Context

gha-scaleset needs config that comes from a remote source (git), is
re-fetched periodically, and is applied in-process without a restart
(GHA-029). The owner wants this as a **standalone Go module**, reusable in
other projects. gha-scaleset is its first consumer.

Today gha-scaleset resolves its config once at start, into structs that are
copied into each component. Nothing can change at runtime.

## Goal

A Go module `libs/go/configuration` providing:

- a `Configuration` interface: the app reads values **by key at the point of
  use**, so it always sees the latest ones;
- `ReloadableConfiguration`, the real implementation: layered sources,
  periodic reload, change notification;
- `StaticConfiguration`, a fixed map for tests and simple uses;
- sources: a local file and git (HTTPS and SSH), behind a `Source` interface.

## Scope

- Module path `github.com/bigbadbyte/lib-devops/libs/go/configuration`.
  Its own `go.mod`. Released with subdirectory tags
  (`libs/go/configuration/v0.1.0`), so consumers pin versions. Other
  projects need `GOPRIVATE=github.com/bigbadbyte/*` and git credentials
  (the repository is private).
- Dependencies: `gopkg.in/yaml.v3` (YAML) and `golang.org/x/crypto/ssh` (the
  git SSH transport, +0.5 MiB). No go-git: measured at +5.2 MiB and 44
  modules (GHA-029 §2).
- Generic. No knowledge of any consumer's keys, profiles or semantics.

Out of scope (owner: "not yet"):
- persisting `Set` values across restarts;
- an admin API for `Set` / `Remove`;
- source types other than file and git.

## Design

### 1. Interface

```go
package configuration

type Configuration interface {
	Load(ctx context.Context) error                 // fetch every source, merge, swap, notify
	Get(key string) string                          // raw (debug, dumps); typed reads below
	Has(key string) bool
	Set(key string, v any) (old any, err error)     // runtime override
	Remove(key string) (old any, err error)         // removes the runtime override
	OnChange(patterns []string, fn func(Change)) (unsubscribe func())
	Sub(prefix string) Configuration                // scoped view: "profiles.default"
	Snapshot() Configuration                        // frozen, for one decision
	Keys(pattern string) []string
}

// AnyKey matches every key in OnChange.
const AnyKey = "**"

// Typed reads (Go has no generic methods on interfaces):
func Get[T any](c Configuration, key string) (T, error)
func GetOr[T any](c Configuration, key string, def T) T
```

- **Keys** are dotted paths into a tree: `profiles.default.maxRunners`,
  `runner.timeouts.idle`. Lists are values, not addressable by index (keeps
  patterns simple).
- **Typed reads** convert from the stored YAML value. Supported types:
  - Go scalars, slices and maps;
  - `time.Duration` (`"30m"`), `net/netip.Addr`;
  - anything implementing `encoding.TextUnmarshaler`.
  A conversion failure returns an error (`Get`) or the default (`GetOr`).
  It is never a panic.
- **Consumers may wrap the module with their own typed key catalog.** For
  example, gha-scaleset can generate `keys.MaxRunners` from its option table
  for compile-time key checks. The module itself stays string-keyed.

### 2. Layers, nulls, `Set`

Effective value of a key, highest wins:

    defaults < source(s) in order < env < flags < runtime overrides (Set)

- **Source content is a patch.** Each `Load` applies the fetched document to
  that source's layer:
  - a key present with a value: set;
  - a key present with `null`: **removed** from the layer (falls back to
    lower layers or the default);
  - a key **absent: unchanged**, it keeps its previous value from that layer.

  To clear a key you write `key: null`. Deleting the line in the source
  leaves the old value. A mapping set to `null` (e.g.
  `profiles: {old: null}`) removes the whole subtree.
- **Explicit empty** is `[]`, `{}` or `""`, never `null`.
- **Runtime overrides (`Set`)** sit on top and survive reloads, with one
  exception: **edge-triggered** override. When a source's value for that key
  **changes** (compared with that source's previous value), the override for
  that key is dropped and the new source value takes effect. A source that
  keeps sending the same value never cancels a `Set`.
- `Remove(key)` removes the runtime override only (falls back to the layers).
  To remove a key from the effective config, the source sends `null`.
- In memory only for now. A restart starts without runtime overrides
  (owner: "not yet").

### 3. Validation: the shotgun

The module does **no semantic validation**. It only refuses what it can't
represent:

- **Unparsable document:** nothing from that version applies, the previous
  layer stays, and the module logs an ERROR and increments the error counter.
- Everything else is applied as sent. A wrong-typed or nonsensical value is
  the consumer's problem at read time: a typed `Get` returns an error and the
  consumer logs and handles it.
- **Exception, the source's own settings (§5):** they must keep the next poll
  working.

### 4. Change notification

- `OnChange(patterns, fn)` patterns use `*` for one path segment and `**`
  for any depth (`profiles.*.maxRunners`, `profiles.*`, `**` = `AnyKey`).
- After a `Load` (or `Set` / `Remove`) produces a new effective tree:
  1. one atomic swap;
  2. each handler whose patterns match at least one changed key is called
     **once per change set**.

```go
type Change struct {
	Keys     []string      // changed effective keys (added, removed, modified)
	Old, New Configuration // frozen snapshots before/after
}
```

- Handlers run sequentially on the reloader goroutine, in registration
  order. A handler that panics is recovered and logged, and the others still
  run. A slow handler delays the next reload; it does not block readers.
- Readers are lock-free: `Get` reads the current snapshot through an
  `atomic.Pointer`.
- `Snapshot()` returns the current frozen tree, so a consumer can take one
  per decision and never mix old and new values.
- `Sub(prefix)` views carry the prefix. `OnChange` on a Sub view registers
  prefixed patterns.

### 5. Sources and the reloader

```go
type Source interface {
	Name() string
	Fetch(ctx context.Context) (doc []byte, version string, err error)
}
```

- Each source is registered by type name (`file`, `git`), so new types are
  additive (AGENTS.md rule 1).
- **file:** reads a local YAML file. The version is the content hash, so an
  unchanged file is a no-op.
- **git:** fetches one file at a ref, using a minimal git protocol v2 client:
  1. `ls-refs` resolves the ref (branch, tag, or the default branch);
  2. `fetch` with `deepen 1` and `filter blob:none` gets the commit and trees;
  3. walk the trees to the path;
  4. `fetch` that one blob.
  - The version is the commit id.
  - Every decoded object's hash is verified (SHA-1 and SHA-256 repositories).
  - Transports: HTTPS (stdlib `net/http`, basic auth) and SSH
    (`x/crypto/ssh`, key auth, mandatory `known_hosts`).
  - Servers without protocol v2 or `filter` fail with a clear error.
- **Reloader:** `Start(ctx)` runs `Load` every `interval` (± 10% jitter),
  with a `timeout` per fetch, and backs off on errors. `Trigger()` asks for
  an immediate load, which a consumer maps to SIGHUP. A fetch error keeps
  the current tree.
- **Mirror to disk (optional):** after each successful fetch, the source's
  raw document is written atomically (temp, fsync, rename, 0600) to a file
  the consumer names, plus a `.src` sidecar (origin, ref, version, time).
  When the source is unreachable at start, the consumer can load that file
  instead.

### 6. The source's own settings, and allowed origins

The source settings live in the config tree under a key the consumer names
(gha-scaleset: `config.src.*`), so the fetched document can update them. To
keep the next poll working and stop credentials from leaking:

- **Bootstrap values** (CLI or env) seed the settings. The secret itself
  (`secretFile`, or an env var) is **never** settable from a fetched document.
- **`config.src.origins: []string`** is a list of regular expressions over
  the normalized origin URL. A changed `url` is accepted only if it matches
  at least one origin.
  - Each regex is anchored implicitly (`^…$`) so it can't match only a
    prefix; e.g. `https://github\.com/evil` must not match
    `https://github.com/evil.example`.
  - It matches the **normalized** URL: lowercased scheme and host, default
    ports removed, `git@host:path` rewritten to `ssh://git@host/path`, no
    credentials, no query.
  - **Bootstrap:** the bootstrap `url` must itself match the origins.
    Default when none are given: exactly the bootstrap `url`, so nothing may
    change the origin.
- **`origins` is CLI/env only.** If the fetched document could widen it, the
  check would be pointless.
- **Any change** to the source settings (`url`, `ref`, `path`,
  `interval`, `timeout`, `identity`) is applied only after a **trial fetch**
  with the new settings succeeds. Otherwise the old settings stay, the module
  logs an ERROR, and the rest of the document still applies. This is the
  one place the module validates.

### 7. Observability (hooks, no metrics library)

- `WithLogger(*slog.Logger)`.
- An `Observer` interface the consumer implements:
  `Loaded(source, version string, changedKeys int)`, `LoadFailed(source,
  err)`, `HandlerPanicked(pattern, recovered any)`.
  gha-scaleset maps these to its Prometheus metrics. The module itself has
  no metrics dependency.
- `Diff(old, new Configuration, mask func(key string) bool) []string` returns
  a per-key diff, with consumer-masked secrets, for logs.

## Acceptance criteria

- [x] Module at `libs/go/configuration` with its own `go.mod`, README,
      PROJECT.md, CI workflow, `make gate` (vet, race tests, coverage floor,
      size caps; DEVELOPMENT.md).
- [x] Interface and `ReloadableConfiguration`, `StaticConfiguration`, typed
      `Get`/`GetOr`, `Sub`, `Snapshot`, `Keys`.
- [x] Layers and nulls: present sets, `null` removes (scalar and subtree),
      absent keeps; explicit empty differs from null (tests).
- [x] Edge-triggered `Set`: survives reloads; dropped only when that
      source's value for the key changes (tests).
- [x] `OnChange` with `*`/`**`: once per change set; old and new snapshots;
      panic isolation; unsubscribe (tests, `-race`).
- [x] Concurrency: lock-free reads during reloads; no torn reads (race
      test with concurrent readers and reloads).
- [x] file source; git source over HTTPS and SSH:
  - [x] ref resolution, one-file fetch, hash verification;
  - [x] clear errors for: missing ref or path, auth failure, host-key
        mismatch, no v2 or no filter;
  - [x] tests against an in-process server, plus `git upload-pack` when git
        is present;
  - [x] live against GitHub, public repository over HTTPS (default
        branch, branch, annotated tag, missing path), 2026-11-16.
  - [x] live against a **private** repository (scratch Gitea in docker,
        2026-11-17; owner had no GitHub credentials): read-only token
        over HTTP(S), read-only deploy key over SSH, refusals for
        anonymous, wrong token, wrong key, host-key mismatch
        (`tools/gha-scaleset/docs/spikes/config-reload-2026-11/`).
- [x] Origins: anchored regex over the normalized URL; bootstrap must match;
      default = bootstrap URL only; `origins` and secrets not settable from a
      document; trial fetch before applying source changes (tests,
      including bypass attempts: suffix hosts, userinfo `@` tricks,
      `git@` vs `ssh://`, case, ports).
- [x] Secrets never in argv, logs, errors, `Diff` or the mirror file's `.src`.
- [x] Mirror to disk: atomic, 0600, `.src` sidecar; usable as the start
      fallback.
- [x] Released as `libs/go/configuration/v0.1.0` (tag on 914a089).
      **Untested:** consuming it from outside this repo with `GOPRIVATE`
      (`go get ...@v0.1.0` could not authenticate from the agent's
      environment; owner accepted it as untested, 2026-11-17). Nothing
      depends on it yet: gha-scaleset uses a local `replace`.

## Decisions (owner, 2026-11-16)

1. RFC prefix `CFG`, module path `libs/go/configuration`.
2. Edge-triggered `Set` (§2): a source overrides a runtime `Set` only when
   its own value for that key changes.
3. `origins`: implicitly anchored, matched on the normalized URL, CLI/env
   only; default is the bootstrap URL only (§6).
4. Validation is limited to "the document parses" and the source settings
   (trial fetch). Wrong-typed values are reported when read (§3, §6).
5. Not yet: persisting `Set` across restarts; an admin API.

## Completion

- Commit/PR: released with gha-scaleset 0.19.0 (914a089); tag
  `libs/go/configuration/v0.1.0`. Consumed by gha-scaleset 0.19.0-0.19.2.
- Date: 2026-11-17
- Notes: live through GHA-029 (reload, git over HTTPS and SSH against a
  private Gitea, public github.com). Untested: `go get` with `GOPRIVATE`
  from another module (see the last criterion).
