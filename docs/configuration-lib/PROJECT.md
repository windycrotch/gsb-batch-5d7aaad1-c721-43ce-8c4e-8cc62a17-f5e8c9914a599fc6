# PROJECT.md — libs/go/configuration

Component context (repository map: [../../PROJECT.md](../../PROJECT.md)).

- **What:** a reusable Go configuration module: layered, reloadable,
  read by key at the point of use; file and git sources. Spec:
  [CFG-001](../../rfc/archive/CFG-001-reloadable-configuration-module.md).
  Usage and model: [README.md](README.md).
- **RFC prefix:** `CFG`.
- **Consumers:** runbox (GHA-029). Other projects import it by module
  path; the repo is private (`GOPRIVATE`).
- **Dependencies:** `gopkg.in/yaml.v3`, `golang.org/x/crypto` (SSH). No
  go-git: measured +5.2 MiB / 44 modules (GHA-029 §2).

## Invariants

1. No consumer knowledge: no keys, profiles or semantics of any app.
2. Readers never lock and never see a half-applied reload.
3. A source's secret, secretFile and origins never come from a fetched
   document; an origin change outside the origins is refused.
4. The only validation is "parses" (and a trial fetch for source-setting
   changes); everything else is the consumer's at read time.
5. Every git object used is verified by hash; the pack checksum too.

## Layout

| Path | What |
|---|---|
| `configuration.go` | interfaces (`Configuration` = `Reader` + `Writer` + `Observable` + `Load`), `Get`/`GetOr` |
| `tree.go`, `pattern.go`, `convert.go` | tree, patches and nulls, key patterns, typed conversion |
| `reloadable.go`, `static.go`, `view.go`, `sub.go`, `handlers.go` | implementations, frozen snapshots, `Sub` views, `OnChange` |
| `source.go`, `managed.go`, `origin.go`, `mirror.go`, `reloader.go` | sources registry, file source, managed settings + origins, mirror, reload loop |
| `git/` | protocol-v2 one-file fetch over HTTPS and SSH; integration tests against real `git http-backend` / `git upload-pack` (skipped without git) |

## Build, test, release

- `make gate` in this directory: vet (also darwin), race tests, size caps,
  coverage floor (tools from `tools/gha-scaleset`).
- CI: `.github/workflows/libs-go-configuration-pr.yaml` (on changes here).
- Release: version in `VERSION`; tag `libs/go/configuration/v<version>`
  on the released commit **by hand** (no release workflow yet; like
  devops-v0.2.0, CT-022): `git tag -a libs/go/configuration/v0.1.0 -m ...`
  and `git push origin libs/go/configuration/v0.1.0`. Consumers outside
  this repo pin that tag in `go.mod`; inside this repo runbox uses a
  `replace` to the directory (its CI runs on changes here too).
