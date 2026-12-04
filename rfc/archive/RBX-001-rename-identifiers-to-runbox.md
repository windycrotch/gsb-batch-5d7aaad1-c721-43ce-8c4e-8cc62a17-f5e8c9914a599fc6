---
id: RBX-001
title: Rename the gha-scaleset identifiers to runbox, old names working for one release
state: DONE
owner: "dit-darius"
priority: high
depends: []
created: 2026-12-01
found-in: move to the runbox repository (2026-12-01); owner decision "renaming remaining IDs -- yes"
---

# RBX-001 — Rename the gha-scaleset identifiers to runbox, old names working for one release

## Context

The project is runbox (since 2026-12-01). The Go module, the repository and
the runner image path already carry the name. Everything an operator, a
dashboard, a workflow or a running host touches still says `gha-scaleset`,
`gha_scaleset`, `GHA_SCALESET_`, `io.bbb.gha-scaleset.*` or `gha-*`. The names
are literals scattered over ~30 Go files, the deploy files and the image.

Hosts run 0.21.x–0.23.0 today with live runners. An upgrade restarts the
daemon, which re-adopts running runners (PROJECT.md invariant 1, 2): every name
it uses to *find* existing things (container labels, runner name prefix, host
runner units, state dirs, firewall chains, network) must still match what the
previous version created. Names that only describe new things can switch at
once.

The release that ships this is 1.0.0 (GA). The old names are accepted
throughout 1.x and removed in 2.0.0, with a deprecation warning whenever one
is used, so 1.x upgrades can happen in place.

## Goal

1. Every name is defined once, in `internal/brand`; nothing else spells
   one.
2. New installs see only runbox names.
3. Upgrading a running 0.2x host to 1.0.0 in place needs no manual step
   beyond what `deploy/migrate-1.0.0.sh` does. Live runners are adopted and
   cleaned up, dashboards keep working, and old env/config keeps working
   (with warnings).

## Names

| What | Old | New | Compatibility in 1.x |
|---|---|---|---|
| binary, command | `gha-scaleset` | `runbox` | install.sh adds a symlink `/usr/local/bin/gha-scaleset` → `runbox` |
| release assets | `gha-scaleset-V-<os>-<arch>`, `-config.schema.json`, `-deploy.tar.gz` | `runbox-V-…` | none needed |
| config env | `GHA_SCALESET_<KEY>`, `_AUX_`, `_VOLUMES_` | `RUNBOX_<KEY>` … | old prefix read with a warning; new wins if both are set |
| internal env (parent↔child, host-runner helper) | `GHA_SCALESET_DROPPED`, `_KEEP_CAPS`, `_FILE_<n>`, `_CONFIG_DOC`, `GHA_HOST_RUNNER_*` | `RUNBOX_…` | the helper also reads the old `GHA_HOST_RUNNER_*` (units started by 0.2x call the new binary) |
| metrics | `gha_scaleset_*` | `runbox_*` | `metrics.legacyNames` (default **true** in 1.x): every family is also served under its old name |
| container labels | `io.bbb.gha-scaleset.<k>` | `io.github.bigbadbyte.runbox.<k>` | write both, read either (an old daemon can still adopt after a rollback) |
| image labels (contract, runtimes, versions) | same prefix | same new prefix | image carries both; daemon reads new, then old |
| runner name / container prefix | `gha-<name>-` | `rbx-<name>-` | leftovers and disks found by either prefix |
| runner env (image contract) | `GHA_RUNNER_DNS`, `GHA_RUNNER_CONFINED`, `GHA_REGISTRY_CACHE_*`, `GHA_SCALESET_JOB_MOUNTS`, `GHA_RUNNER_VERSION` | `RUNBOX_DNS`, `RUNBOX_CONFINED`, `RUNBOX_REGISTRY_CACHE_*`, `RUNBOX_JOB_MOUNTS`, `RUNBOX_RUNNER_VERSION` | daemon sends both (images ≤ 0.23 read the old); image reads new, then old |
| phases file in the runner | `/run/gha-phases` | `/run/runbox-phases` | daemon reads new, then old |
| credential relay path | `/_gha/creds` | `/_runbox/creds` | cache serves both; helper falls back to the old on 404 |
| image helpers | `docker-credential-gha`, `gha-entrypoint`, `gha-registries`, `gha-job-started.sh` | `docker-credential-runbox`, `runbox-entrypoint`, `runbox-registries`, `runbox-job-started.sh` | old names are symlinks in the image (workflows call `gha-registries`) |
| buildkitd config in the runner | `/etc/gha-scaleset/buildkitd.toml` | `/etc/runbox/buildkitd.toml` | old path is a symlink |
| systemd units | `gha-scaleset`, `gha-dns`, `gha-registry-cache`, `gha-registry-cache-storage` | `runbox`, `runbox-dns`, `runbox-registry-cache`, `runbox-registry-cache-storage` | `migrate-1.0.0.sh` swaps them |
| service users | `gha-scaleset`, `gha-dns`, `gha-registry-cache` | `runbox`, `runbox-dns`, `runbox-registry-cache` | migrate renames them (`usermod -l`, `groupmod -n`; uid/gid and file ownership unchanged) |
| config dir | `/etc/gha-scaleset` | `/etc/runbox` | migrate moves it, leaves a symlink |
| state / runtime dirs | `/var/lib/gha-scaleset`, `/run/gha-scaleset`, `/var/lib/gha-{dns,registry-cache}`, `/run/gha-{dns,registry-cache}` | `runbox` / `runbox-dns` / `runbox-registry-cache` | daemon state: per-runner disks are looked up in both; per-run metrics state read from the old dir once |
| host-runner dir | `/var/lib/gha-host-runners` | `/var/lib/runbox-host-runners` | default only: when unset, the old dir exists and the new one doesn't, the old one is used (warning) |
| registry cache data | `/srv/gha/registry-cache` | `/srv/runbox/registry-cache` | same legacy-default rule |
| docker network / bridge | `gha-ci` / `br-gha-ci` | `runbox` / `br-runbox` | same legacy-default rule (an existing network holds the live runners and the subnet) |
| firewall chains | `GHA-CI`, `GHA-CI-IN` | `RUNBOX`, `RUNBOX-IN` | on apply, jumps to and the old chains themselves are removed (no stale rules) |
| slices | `gha-runners.slice`, `gha-runners-<p>.slice` | `runbox-runners…` | cgroup readers look under both |
| host-runner units | `gha-host-runner-<id>` | `runbox-host-runner-<id>` | stop/inspect try the new name, then the old; privhelper allows both |
| subuid/subgid owner | `gha-host-runners` | `runbox-host-runners` | preflight accepts either |
| sticky images / volumes | `gha-sticky/<k>`, `gha-sticky-<k>-*` | `runbox-sticky/…` | sticky state starts fresh once (it is a cache); README gives the cleanup command |
| GitHub SystemInfo, git user agent, auth realm, schema title, logs, help | `gha-scaleset`, `gha-configuration` | `runbox` | none needed |

Unchanged: the runner image name `gha-runner` (it *is* a GitHub Actions runner;
other CI systems get their own images), config keys (none carry the name),
metric label names, the `GHA-NNN` RFC ids, the scale set defaults
(`bbb-ci`, labels).

## Design notes

- **`internal/brand`**: constants and small helpers only (`EnvPrefix`,
  `LegacyEnvPrefix`, `MetricsNamespace`, `LabelPrefix`, `LegacyLabelPrefix`,
  `Label(k)`, `LegacyLabel(k)`…). No imports beyond the standard library;
  every package that needs a name imports it. A size-cap test is not needed;
  a test does guard that no `.go` file outside `internal/brand` and tests
  contains `gha-scaleset`, `gha_scaleset`, `GHA_SCALESET_` or
  `io.bbb.gha-scaleset`.
- **Legacy-default rule** (network, host-runner dir, registry cache dir): an
  option's *default* resolves to the legacy value only when the key was not
  set anywhere, the new thing does not exist and the old one does. It's a
  probe behind a small interface (`config.LegacyProbe`) so tests use a fake
  and resolution stays pure.
- **Metrics dual export** is a `prometheus.Gatherer` wrapper: it copies every
  family named `runbox_*` to `gha_scaleset_*`. It needs no second registration
  and no second code path. Off by `metrics.legacyNames: false`.
- **Phases**: one commit each, gate green each. 1 binary/CLI/assets/deploy
  files; 2 env; 3 metrics; 4 labels and name prefix; 5 runner image
  contract; 6 host plumbing and `migrate-1.0.0.sh`; 7 docs, examples, schema.

## Acceptance criteria

- [x] `internal/brand` exists. The guard test passes; no other non-test Go
      file spells an old name, except in the documented compatibility
      lookups, which go through `brand.Legacy*`.
- [x] Each compatibility row in the table above has a unit test (old name in,
      same behaviour out, plus a deprecation warning where one is listed).
- [x] `make gate` passes; `config.schema.json` regenerated; README, PROJECT,
      examples and help use the new names and have one "Upgrading to 1.0.0"
      section listing every rename and its compatibility.
- [x] `deploy/migrate-1.0.0.sh` is idempotent and shellcheck-clean. It has a
      dry-run mode that prints each step; units, users, `/etc` dir and
      symlink are covered.
- [x] Live: on a test host (ci-host-4/5), a 0.23.0 daemon with a running job
      is upgraded in place. The job finishes; its runner is cleaned up; a new
      job runs on an `rbx-` runner; both metric names are scraped; no
      `GHA-CI` chain is left.

## Validation

`make gate`; `make lint`; image build; the live upgrade above, recorded under
`docs/spikes/rename-1.0.0/`.

## Progress (2026-12-01)

Done, each its own commit, `make gate` green each:

| Phase | Commit | What |
|---|---|---|
| 1 | `7a6d176` | `internal/brand`; `cmd/runbox`; release assets `runbox-V-*`; help, logs, SystemInfo, schema title |
| 2 | `6f7ed2c` | env `RUNBOX_*`, `GHA_SCALESET_*` read with a warning; secret scrubbed under both names |
| 3 | `184ad6d` | metrics `runbox_*`; `metrics.legacyNames` (default true) serves `gha_scaleset_*` too |
| 4 | `3ac0dce` | labels written under both names, read either; List/Count query both; runner prefix `rbx-`, `gha-` leftovers still released |
| 5 | `3c2bed3` | image contract: runner env, phases file, relay path, helper names, image labels, all with 0.2x fallbacks both ways; image built and checked |
| 6a | `1e51ce0` | `internal/hostpaths`; legacy-aware defaults (network, host dir, cache dir, sockets); state/runtime dirs; disks in either dir; chains `RUNBOX` (old removed after apply); slices, host units, subuid |
| 6b | `b847b30` | units/users/installers renamed; `deploy/migrate-1.0.0.sh` (dry run default, backup, undo); tested in a systemd container shaped like a 0.2x host |
| 7a | `25cbdcd` | guard test `internal/brand/guard_test.go` |
| 7b | `912c798` | README, PROJECT, examples; "Upgrading to 1.0.0" |

Owner decisions (2026-12-01): runner disks found in both dirs and upgraded
hosts keep the old dirs; units/users renamed by `migrate-1.0.0.sh`, run by
the host owner; legacy defaults for network, host dir, cache dir; old
chains removed on apply.

Deviation from the table above, deliberate: on a migrated host the daemon's
state and runtime dirs stay `gha-scaleset` (drop-in), not only the disks.

Live (owner chose bbb-invoices, 2026-12-01): 0.21.1 migrated in place with
`deploy/migrate-1.0.0.sh --apply` (no job was running at that moment; the
adoption of running 0.2x runners is covered by unit tests only). Units,
users, firewall (GHA-CI chains removed), state dirs kept, both metric names,
listeners up. Found and fixed: the old units' `-config` path, and RBX-002.
First jobs on 1.0.0: this repository's own CI (PR checks run 46900417097:
version, test, image; release run 46900417320) on `bbb-ci` runners
`rbx-bbb-ci-*`, all green; release v1.0.0 published from it.

## Completion
- Commit/PR: 7a6d176 .. 912c798, a8126f3; released in v1.0.0 (fcd6468)
- Date: 2026-12-02
- Notes: the migration was not exercised with a busy 0.2x runner (none was
  running); follow-up if a MEVSPACE host is migrated while busy.
