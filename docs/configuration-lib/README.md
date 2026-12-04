# configuration — layered, reloadable configuration for Go

Module `github.com/bigbadbyte/lib-devops/libs/go/configuration` (rfc
[CFG-001](../../rfc/archive/CFG-001-reloadable-configuration-module.md)).
Code reads configuration **by key at the point of use**, so it always sees
the latest values; reloads swap the whole tree atomically and notify the
parts that hold copies.

```go
import (
	"github.com/bigbadbyte/lib-devops/libs/go/configuration"
	_ "github.com/bigbadbyte/lib-devops/libs/go/configuration/git" // registers source type "git"
)

src, _ := configuration.NewSource("git", map[string]any{
	"url": "https://github.com/acme/infra", "ref": "main", "path": "hosts/a/app.yaml",
	"secret": os.Getenv("APP_CONFIG_TOKEN"),
})
cfg := configuration.NewReloadable(
	configuration.WithDefaults(defaults),
	configuration.WithSource(&configuration.Mirror{Source: src, Path: "/etc/app/config.yaml", FallbackOnError: true}),
	configuration.WithEnv(envTree), configuration.WithFlags(flagTree))
_ = cfg.Load(ctx)
go configuration.NewReloader(cfg, 5*time.Minute, 30*time.Second).Run(ctx)

max := configuration.GetOr(cfg, "pool.max", 4)              // typed read, always current
cfg.OnChange([]string{"pool.*"}, func(c configuration.Change) { resizePool(c.New) })
```

## Model

- **Keys** are dotted paths into a YAML tree (`profiles.a.maxRunners`).
- **Layers**, highest wins: defaults < sources (in order) < env < flags <
  runtime overrides (`Set`).
- **Documents are patches.** A key present sets; `null` removes it (a
  scalar or a whole subtree; lower layers show again); an **absent key keeps
  its previous value**. Explicitly empty is `[]`, `{}` or `""`, never `null`;
  a non-empty map merges into the previous one, an empty map `{}` replaces it.
- **`Set` survives reloads** until a source changes its own value for that
  key (edge-triggered): a source that keeps sending the same value never
  cancels it. `Remove` drops the override only. In memory only.
- **Validation:** a document must parse as a YAML mapping, otherwise that
  source keeps its previous layer and the error is reported. Nothing else is
  validated: a wrong-typed value is an error when read (`Get`) or the default
  (`GetOr`).
- **Reads** are lock-free on an immutable snapshot. `Snapshot()` freezes one
  for several consistent reads; `Sub(prefix)` is a live view of a subtree.
- **`OnChange(patterns, fn)`**: `*` = one segment, `**` (= `AnyKey`) any
  depth; a pattern also matches keys below what it names (`profiles.*`
  matches `profiles.a.max`, so removing profile `a` notifies it). One call per
  change set with the matching keys and old/new snapshots; handlers run in
  order; a panic is recovered and reported, the others still run.

**Whole-document sources** (`WithWholeSource`): each fetch replaces that
layer entirely and explicit nulls are kept as values (`Value` returns
`nil, true`), for consumers that give `null` their own meaning. runbox
uses this for its config file.

## Interfaces

`Configuration` = `Reader` (`Get`, `Value`, `Has`, `Keys`) + `Writer` (`Set`,
`Remove`) + `Observable` (`OnChange`, `Sub`, `Snapshot`) + `Load`. Depend on
the smallest one you need. Typed reads: `configuration.Get[T]` and
`configuration.GetOr[T]` (scalars with lossless conversion, `time.Duration`,
`encoding.TextUnmarshaler`, slices, maps, structs via YAML).

Implementations: `Reloadable` (layers, sources, reload) and `Static` (fixed
tree, for tests and derived configurations; `Set`/`Remove`/`Replace` notify
like a reload: `Replace` publishes a whole computed tree in one step).

## Sources

`Source` = `Name()` + `Fetch(ctx) (doc, version, err)`; an unchanged
version is not re-applied. Types register by name (`RegisterSource`):

| Type | Settings | Version |
|---|---|---|
| `file` | `path` | content hash |
| `git` (package `git`) | `url` (https or ssh / `git@host:path`), `ref` (branch or tag; default HEAD), `path`, `identity`, `secret` or `secretFile` (HTTPS token / SSH private key), `knownHosts` (SSH, required) | commit id |

The **git** source is a small protocol-v2 client (no git binary, no
go-git): `ls-refs`, a shallow blob-less fetch of the commit's trees, then
that one blob; every object hash and the pack checksum are verified (SHA-1
and SHA-256 repositories). Needs a server with protocol v2 and fetch filters
(GitHub, GitLab, Gitea, Bitbucket); errors say so otherwise. SSH: key auth,
host key checked against `knownHosts` (no trust on first use).

Wrappers:

- `Mirror{Source, Path, FallbackOnError}` writes each fetched document
  atomically (0600) plus `Path.src` (source, version, time; never secrets);
  with `FallbackOnError` an unreachable source serves the last mirror.
- `ManagedSource` keeps a source's own settings in the tree it feeds (key
  e.g. `config.src`), so a document can move its `ref`/`path`/`url`:
  - a changed `url` must match the **origins** (regexes, implicitly
    anchored, matched on `NormalizeURL`: lowercase scheme/host, default
    port dropped, scp form → `ssh://`, no password/query); default origins
    = exactly the bootstrap URL;
  - any change is applied only after a **trial fetch** with it succeeds;
  - `secret`, `secretFile` and `origins` are never taken from a document.

`Reloader` loads every interval (±10% jitter), with a timeout per load,
backoff after errors, and `Trigger()` for an immediate load (map SIGHUP).
`Observer` gets `Loaded` / `LoadFailed` / `HandlerPanicked` (map to metrics).

## API at a glance

| Symbol | What |
|---|---|
| `NewReloadable(opts...)` | the real implementation; options `WithDefaults`, `WithSource` (patch documents), `WithWholeSource` (whole documents, nulls kept), `WithEnv`, `WithFlags`, `WithLogger`, `WithObserver` |
| `NewStatic(tree)`, `NewStaticYAML(doc)` | fixed configuration; `Set`/`Remove`/`Replace(tree)` notify |
| `Get[T]`, `GetOr[T]` | typed reads |
| `AnyKey` | `"**"`, every key in `OnChange` |
| `Diff(old, new, mask)` | per-key diff lines (`+k: v`, `-k: v`, `k: a -> b`), masked keys as `***` |
| `Source`, `RegisterSource`, `NewSource`, `SourceTypes` | source port and registry |
| `FileSource{Path}`, `DocSource` | a local file; an in-memory document (`SetDoc`) |
| `git.Source`, `git.FromSettings` | one file at a ref over HTTPS/SSH (package `git`, registers type `git`) |
| `ManagedSource`, `NewOrigins`, `NormalizeURL`, `ErrOrigin` | source settings kept in the tree, limited to allowed origins |
| `Mirror` | atomic copy of each fetched document + `.src`, fallback when unreachable |
| `NewReloader(c, interval, timeout)`, `Trigger` | the reload loop |
| `Observer` | `Loaded`, `LoadFailed`, `HandlerPanicked` hooks |
| `ErrReadOnly` | `Set`/`Remove`/`Load` on a frozen view |

## Develop and release

`make gate` (vet incl. darwin, race tests, size caps, coverage ≥ 80% per
package; the cap and coverage tools are runbox's). Released with
subdirectory tags: `libs/go/configuration/vX.Y.Z` (see
[PROJECT.md](PROJECT.md)). Consumers outside this repo need
`GOPRIVATE=github.com/bigbadbyte/*` and git credentials (private repo).
