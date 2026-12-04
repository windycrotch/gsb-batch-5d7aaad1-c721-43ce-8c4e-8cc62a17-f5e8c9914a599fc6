---
id: GHA-029
title: Config from a remote source (git first), kept in sync, reloaded in-process
state: DONE
owner: "dit-darius"
priority: medium
depends: [CFG-001, GHA-028]
created: 2026-11-16
found-in: owner request 2026-11-16 (bootstrap by scp + CLI args; gitops; reloadable config)
---

# GHA-029 — Config from a remote source (git first), kept in sync, reloaded in-process

> **Revision 3, accepted by the owner 2026-11-16.** The generic part
> (Configuration interface, layers, nulls, reload, change notification, file
> and git sources, origins) is its own module,
> [CFG-001](CFG-001-reloadable-configuration-module.md). This ticket covers
> how gha-scaleset uses it. Implementation waits for the owner's go-ahead.
>
> `depends: GHA-028` only for ordering; there is no code dependency.

## Context

Facts the design must respect (code survey 2026-11-16):

- **Config is read once.** With `user:` the root parent reads the config and
  the App keys and hands them to the dropped child in env. The child never
  reads them from disk again.
- **Root-only work runs once, before the drop** (`rootphase.go`):
  - runner network and iptables firewall;
  - systemd slices;
  - state dirs and the kept capability set;
  - the privilege helper's policy (allowed bind paths and slices).
- **Values are copied at start.** One goroutine per profile;
  `scaler.New(Options)` copies `MinRunners`, `MaxRunners` and the runner
  `Template`; the global `Budget` size is fixed. There is no per-profile
  stop/start, no SIGHUP handling and no `ExecReload`.
- **Restarts are already job-safe.** Busy runners keep running and the next
  process adopts them.

## Goal

1. **Bootstrap:** copy the binary to the host and start it with CLI/env only.
   It fetches the config from git and runs.
2. **Gitops:** re-fetch every 5m (and on SIGHUP or a local edit), then apply
   **in-process**. A self-restart happens only where root is needed (§4).
3. **Shotgun:** the fetched config is applied as sent. Only the source
   settings are validated, so the next poll still works. A bad value fails
   where it is used: logged, counted, and the daemon keeps running.

## 1. Bootstrap options (CLI / env)

| Option | Meaning |
|---|---|
| `--config.src.type` | `git` (CFG-001 sources) |
| `--config.src.url` | `https://…` or `ssh://…` / `git@host:owner/repo` |
| `--config.src.ref` | branch or tag (default: the remote's default branch) |
| `--config.src.path` | file in the repository |
| `--config.src.identity` | HTTPS user / SSH user |
| `--config.src.secretFile` / env `GHA_SCALESET_CONFIG_SRC_SECRET` | token or SSH key; never from a fetched document |
| `--config.src.knownHosts` | SSH `known_hosts` (required for SSH) |
| `--config.src.origins` | regexes of allowed source URLs (CFG-001 §6); CLI/env only; default: the bootstrap URL only |
| `--config.interval` | default 5m; 0 = fetch at start only |
| `--config.timeout` | default 30s |

- `-config` is where the fetched document is mirrored (CFG-001 §5), and it
  is the start fallback when git is unreachable. With no source configured,
  `-config` is itself the source (file source), so a local edit reloads too
  (owner: yes).
- **Secrets from env everywhere:**
  - `GHA_SCALESET_CONFIG_SRC_SECRET`;
  - existing: `GHA_SCALESET_APP_PRIVATEKEY`, `GHA_SCALESET_TOKEN`, and GHA-028
    `GHA_SCALESET_RUNNER_IMAGEAUTH_PASSWORD`;
  - the aux forms `GHA_SCALESET_AUX_<P>_…`.
  Inline secrets inside a fetched document are ignored with a WARN (secrets
  never live in the repository).

## 2. Mapping onto the module

- gha-scaleset builds one `ReloadableConfiguration` with these layers:
  defaults (from the option table) < git or file source < env < flags <
  runtime `Set`. The module does the layering. gha-scaleset adds a
  **profile resolver**, which publishes the **effective** values per profile
  under `profiles.<id>.<key>`:
  - root defaults;
  - aux overrides;
  - root caps (bounded keys).
  Each consumer reads `cfg.Sub("profiles.<id>")`.
- Root-only and host-wide keys are read at the top level.
- A key catalog `keys.*` is generated from the existing option table, for
  compile-time key names and types.
- **Point of use:** every decision reads the config when it needs a value,
  instead of a copy taken at start:
  - each scaler step takes one `Snapshot()` of its profile;
  - the runner `Template` is built from the snapshot at runner start.
  The struct copies in `scaler.Options` and `profile.go` are replaced by
  these reads.
- **Running runners keep their template** (owner: OK). A changed image or
  resource limit applies to the next runner only.

### 2.1 Implementation note (2026-11-17, during phase 2)

The existing resolver (defaults < file < env < flags, aux overlays, bounded
keys, cross-profile checks; `config.Resolve`) stays the **one** merge
implementation, since it is semantic, battle-tested and documented.
Re-implementing it as module layers would duplicate it. So:

- The CFG-001 `Reloadable` holds the **document** layer: a source (file,
  or git in phase 3), with patches and nulls. Its effective tree is the
  document the resolver reads instead of `-config` (env and flags overlay
  it as today).
- After each document change the resolver runs, and the resolved result
  is published as the **effective** tree into a CFG-001 `Static`
  (`Replace`): `profiles.<id>.<key>` plus the root keys. Consumers read and
  subscribe there (point of use, `OnChange`, as in §2 and §4).
- Runtime `Set` (CFG-001) is not exposed by gha-scaleset yet; there is no
  admin API (owner: not yet).
- A resolve error (e.g. a cross-profile check) keeps the last good
  effective tree. That is the existing validation, not new validation; the
  shotgun rule (§1) still holds for everything the resolver accepts.

## 3. Profiles added, changed, removed

A **profile supervisor** subscribes to `OnChange(["profiles.*"])`:

| Change | Effect |
|---|---|
| keys under an existing `profiles.<id>` change | handled by that profile's own subscriptions (§4); the supervisor does nothing |
| a new `profiles.<id>` appears | preflight, then start the profile (listener, scaler, adopt) |
| `profiles.<id>` disappears (`aux: {id: null}`) | stop it as `-delete-scaleset` without `-kill-busy-on-exit`: no new jobs; busy runners finish; the scale set is deleted when empty; the profile's subscriptions are unsubscribed |

Profiles are keyed by id, so renaming one means removing the old id and
adding the new one.

## 4. What reacts to which keys

The handler table, all `OnChange`:

| Keys | Handler |
|---|---|
| `profiles.*.minRunners`, `maxRunners`, `runner.timeouts.*`, `runner.image`, `runner.imageAuth.*`, `runner.resources.max.*`, `runner.sandbox.*` (not `host.*`), `runner.priority`, `runner.registries`, `runner.namePrefix`, `runner.sticky.*`, `runner.dns.fallback` | none: read at the point of use; the next decision or runner sees them |
| `profiles.*.runner.image` | additionally: pull/preflight the image in the background, so the next runner start doesn't wait; a failure is logged and counted, nothing reverts (shotgun) |
| `profiles.*.{driver,url,name,labels,runnerGroup,app.*,token}` | restart that profile's listener and scaler; its runners are kept and re-adopted; labels recreate the scale set as today (only when idle) |
| root `maxRunners` | resize the global budget |
| `logLevel`, `logFormat`, `metrics.runLabels`, `metrics.perRun.*`, `metrics.exemplars` | swap the logger level/handler; metric options |
| `limits.*`, `runner.resources.min.*` | change slice properties; with `user:` via a new privilege-helper op |
| `user`, `network.*`, `runner.network`, `registryCache.*`, `dns.*`, `runner.sandbox.host.{dir,userns}`, `host.*`, `runner.allowedRuntimes`, `metrics.listen`, and any change needing new firewall ports, new capabilities or new helper-allowed paths (`runner.registryMirror`, `runner.dns.use`, `volumes.*` host paths, the first `runtime: host` profile) | **graceful self-restart** (owner: OK): log the keys, exit with a dedicated code, let systemd restart it, adopt the busy runners. These need root, which the dropped child doesn't have. Without `user:` some could be done in-process; kept as a restart for one code path. |

**Unclassified keys.** A test enforces that every option is in exactly one
row, or is listed as point-of-use. A new option can't silently miss a
reload.

## 5. `user:` split

The **root parent** runs the `ReloadableConfiguration` with the source:
- it holds the source secret, fetches, mirrors to `-config`, and checks the
  self-restart keys;
- it forwards each new effective document to the child over the existing
  privilege-helper socketpair (new message type);
- the child applies it to its own `ReloadableConfiguration`, a second
  instance whose only source is "pushed by the parent".

The child never sees the source secret. Without `user:`, one process does
everything.

## 6. Triggers and observability

- Reloader interval 5m, jitter, timeout, backoff (CFG-001 §5).
- **SIGHUP:** sync now. Today a forwarded SIGHUP kills the child; the child
  now ignores SIGHUP and the parent triggers. The unit gets
  `ExecReload=/bin/kill -HUP $MAINPID`.
- **Metrics:**
  - `gha_scaleset_config_reloads_total{result=unchanged|applied|restart|error}`
  - `gha_scaleset_config_version_info{source,version}`
  - `gha_scaleset_config_last_sync_timestamp_seconds`
  - `gha_scaleset_config_apply_errors_total{key}`: point-of-use failures,
    e.g. an image that won't pull.
- **Log:** the per-key diff on every apply (secrets masked), with the
  handlers it triggered.

## 7. `null`: no breaking change (revised during implementation, 2026-11-17)

Planned: CFG-001's patch semantics (`null` = unset) for the config
document, with a migration of `~`-means-off keys. **Not needed and not
done.** gha-scaleset reads its document as a **whole document**
(CFG-001 `WithWholeSource`: every fetch replaces the layer, explicit
nulls are kept as values), so the existing resolver sees exactly the file
as written: `key: ~` keeps today's meaning (aux: reset an inherited
value; `runner.registries: ~`: no registry cache), and a key deleted from
the file falls back to its default. Test: `TestReloadKeepsNullSemantics`.
The patch semantics (absent keeps, `null` removes, edge-triggered `Set`)
stay available in CFG-001 for consumers that layer partial documents;
gha-scaleset has no runtime `Set` yet.

## 8. Phases

1. **CFG-001** module released (`libs/go/configuration/v0.1.0`).
2. **gha-scaleset on the module, without remote sources:**
   - the effective-profile resolver;
   - point-of-use reads;
   - the handler table (§4), including self-restart;
   - the profile supervisor;
   - SIGHUP; local file reload; metrics; the `null` migration (§7).
3. **Git source and bootstrap:**
   - the §1 options and the `user:` split (§5);
   - the start fallback to `-config`;
   - the bootstrap example (unit file with env secrets).

Each phase is released separately with the gate and a live check.

## Acceptance criteria

Status 2026-11-17 (evidence: tests named, live results in
`tools/gha-scaleset/docs/spikes/config-reload-2026-11/results-bbb-invoices-2026-11-17.txt`).

Phase 2:
- [x] Profile resolver publishes effective `profiles.<id>.*` (root
      defaults, aux overrides, caps) from the unchanged `Resolve`
      (`Resolved.Tree`, `TestResolvedTree`; one resolver, §2.1).
- [x] Every option has a reload class (`TestEveryOptionHasReloadClass`);
      shown per option in `-h` and the schema.
- [x] Point-of-use reads: the scaler reads one `Live` snapshot per decision
      (`TestUpdateAppliesToNextDecision`, `TestUpdateTimeoutsAndDefaults`).
- [x] Running runners keep their template; new ones use the new values
      (`TestUpdateAppliesToNextDecision`: old runners `img`, new `img:v2`).
- [x] Profile supervisor: add, change (profile class: only that profile
      restarts), remove at runtime (`TestSupervisorAddChangeRemove`; live
      check 2); removal = stop as on shutdown (busy runners keep running).
- [x] Self-restart keys: graceful restart, exit 75, runner adopted (live
      checks 5, 6); `user:` parent decides (`TestParentWatch`). Beyond the
      per-key class, a change of what the root phase was built from (a
      per-profile mirror port, the first host-runtime profile, volumes)
      restarts too (`rootShape`). Found on the 0.19.0 prod deploy: the
      shape was rendered with `%+v`, which prints pointer addresses, so a
      `registryCache` with `rules` (pointer fields) differed on every read
      and **every reload restarted**. Fixed in 0.19.1 (compared by value;
      `TestRootShapeStableWithPointers` fails with the old rendering;
      live: a copy of the prod config reloaded in-process, same pid).
- [x] A reloaded `runner.image` is pulled and checked before use; a bad one
      keeps the previous settings (live check 4).
- [x] A removed profile's scale set is deleted once its runners are gone
      (live, `TestSupervisorDeletesRemovedScaleSet`).
- [x] SIGHUP reloads (the parent no longer forwards it to the child; the
      child reloads from the parent's copy); a local `-config` edit reloads
      (`TestStartReloadEndToEnd`; live checks 1-4).
- [x] `null`: no migration needed (§7 revised; `TestReloadKeepsNullSemantics`).
- [x] Live, with a job running: change `maxRunners`, `runner.image`, a
      timeout and one profile's labels. Live checks 1-4 covered live,
      topology, invalid and restart without a running job; **a job in
      flight across a reload** is still to do on a bench branch.
      First run on prod (0.19.1, 2026-11-17, bench branch
      `bench/gha-scaleset-reload-inflight`): the in-flight job succeeded
      and kept its image; a later `runner.image` change and its revert
      applied in-process. But the first reload (`maxRunners` + labels:
      both profiles restart) **exited the daemon**: with every profile
      stopped, the supervisor's `wait()` returned and systemd restarted
      it (busy runner adopted, so no job lost). Fixed in 0.19.2:
      `apply` holds the supervisor's wait group for the whole reconcile
      (`TestSupervisorRestartOfAllProfilesKeepsDaemon` fails without it).
      Re-run on 0.19.2 (prod, 2026-11-17): reload 1 (`maxRunners` 4->3,
      `timeouts.idle` 30m->25m, userns-host labels +`reload-probe`: both
      profiles restarted) and reload 2 (`runner.image` 0.19.2->0.19.1)
      kept the pid (676438, NRestarts=0); the in-flight job kept its
      image and succeeded; the next runner started with 0.19.1 and its
      job succeeded; the restore was also a reload, same pid.

Phase 3:
- [x] Bootstrap from a **private** repository over HTTPS (token) and SSH
      (deploy key), with only the binary and env secrets (live,
      2026-11-17). Owner had no private repository or credentials, so: a
      scratch private Gitea in docker (read-only token, read-only deploy
      key). Also live: a `git push` applied in-process (same pids), the
      child never sees the source secret, the secret is not on disk.
      Public github.com over HTTPS checked separately. Not checked:
      github.com with a private repository specifically.
- [x] `origins` enforced (CFG-001 bypass tests; live: a URL outside the
      origins is refused at start, nothing fetched). `config.*` is refused
      in a document (`TestConfigKeysRefusedInFile`), so a document can't
      widen them.
- [x] `user:`: the parent owns the source and secret; the child reads only
      the parent's document copy (`TestParentWatch`, `TestDocSourceForChild`).
- [x] Start fallback to `-config` when the source is unreachable, and a
      clear error without a copy (`TestFetchAtStart`; live checks 3 and 4).

All phases: `make gate` passes; README ("Config reload and config from
git"), example 18, `-h`, schema, unit `ExecReload`, PROJECT.md invariant 15.

## Decisions (owner, 2026-11-16)

1. **Reload in-process**, via a `Configuration` read at the point of use;
   `OnChange` handlers restart what holds copied values. Restart-only keys
   are just a handler (§4).
2. **No go-git.** Use our own git v2 client, in CFG-001.
3. HTTPS **and** SSH.
4. No secrets in the repository; secrets from files **or env**.
5. Interval 5m. A local `-config` edit reloads too.
6. Running runners keep their template.
7. **Fetched documents are patches**: absent = unchanged, `null` =
   remove. A runtime `Set` survives unless the source changes that key.
8. **Shotgun**: validate only the source settings; everything else applies
   as sent.
9. Source URL changes are limited by `config.src.origins` (regexes).
10. Module at `libs/go/configuration` (CFG-001).

11. The `null` breaking change and its migration (§7): accepted.
12. The handler table (§4), including the self-restart row: accepted. Not
    critical; it may be refined during implementation, recorded in
    Completion.

## Completion

- Commit/PR: 0.19.0 (914a089, e0591c1, 9c996d4), 0.19.1 (ea8ba3d,
  fe42ac4), 0.19.2 (c066328) on main; tag `gha-scaleset-v0.19.2`.
- Date: 2026-11-17
- Notes: live on bbb-invoices as 0.19.2 (`systemctl reload` via the
  `reload.conf` drop-in). Bugs found live and fixed: SIGHUP handler
  registered too late (0.19.0 CI), `rootShape` comparing pointer
  addresses so every reload restarted (0.19.1), a reload restarting
  every profile exited the daemon (0.19.2); plus a flaky test kill by a
  late SIGHUP (test-only). Not checked: github.com with a private config
  repository specifically (a private Gitea was used).
