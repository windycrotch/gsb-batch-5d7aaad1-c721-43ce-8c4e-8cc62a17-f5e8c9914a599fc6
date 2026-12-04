# PROJECT.md — runbox

Project context (AGENTS.md §1). Not a specification: the accepted RFC for a task
(`RBX-*`, or the historical `GHA-*` / `CFG-*`, see [rfc/README.md](rfc/README.md))
defines its requirements. Operator documentation: [README.md](README.md).
License: Apache-2.0 ([LICENSE](LICENSE), [NOTICE](NOTICE)).

Go daemon that runs CI runners as single-use, sandboxed boxes on one host,
without Kubernetes: it long-polls the CI system for work and starts a
single-use runner (by default a Sysbox container with its own dockerd) per job,
admitted against the host's capacity. Today the CI system is GitHub Actions
(runner scale sets); the driver interface (`internal/ci`) is meant for others
(rfc GHA-002, GHA-023).

**History.** Until 2026-12-01 this was `tools/gha-scaleset` in the private
`bigbadbyte/lib-devops` monorepo, with its configuration library as the
separate module `libs/go/configuration`. Both moved here with their history
(git filter-repo); the library is now the package `internal/configuration`.

**Names.** The binary, units, users, paths, env, metrics and labels were
renamed from `gha-scaleset` to `runbox` in 1.0.0 (rfc RBX-001). The old names
are still accepted through 1.x (removed in 2.0.0); they and the new ones are
defined only in `internal/brand`, and the guard test
`internal/brand/guard_test.go` keeps them out of every other Go file.

## System map

```text
GitHub (scale set API)                               host (Docker + Sysbox)
  job queued ─▶ message session ─▶ ci.Pool ─▶ scaler ─▶ runtime ─▶ runner container
                (driver/github)    (port)     policy:     (Docker   (own dockerd,
                                              min/max,    adapter)   ephemeral)
                                              budget,
                                              admission
  side services:  registry cache (pull-through, per-runner auth)   firewall (netfw)
                  DNS forwarder (runbox-dns: cache, retry, AAAA policy)
                  metrics (/metrics, /healthz, /readyz)            slices, disk images
```

One daemon serves several profiles (GitHub orgs/repos), each a scale set and a
CI session. The registry cache is a separate service (`runbox
registry-cache`) that runners reach over the runner bridge. The daemon has host
Docker access, the GitHub App key and optional runner-image registry
credentials (`runner.imageAuth`, rfc GHA-028: only for its own pull of
`runner.image`); it never runs job code.

## Domain invariants

A change that breaks one of these is a bug even if every test passes.

1. **One runner = one job.** A runner container handles one job and is then
   removed. On daemon restart busy runners are re-adopted, older idle ones
   removed; host Docker runs with `live-restore` (GHA-004, README "Behaviour").
2. **Capacity is released only after the container is confirmed gone.** A
   runner keeps its budget slot and admission booking through failed removals
   and CI reconnects (GHA-004, GHA-005, GHA-011).
3. **Runners are isolated per their runtime; weaker runtimes need
   `allowedRuntimes`.** Default `sysbox-runc` (user namespace). `runc` and
   `host` protect the host from accidents (no host block devices, read-only
   `/sys` and kernel sysctls, no module loading; `host`: copy-on-write root)
   but not from a deliberate escape, so a profile may use them only when the
   root `runner.allowedRuntimes` lists them. `runner.sandbox.host.userns`
   gives a `host` runner its own user namespace: a deliberate escape is
   stopped (GHA-026 §5). Never `--privileged`, never the
   host Docker socket (except an explicitly `unsafe` extra volume) (GHA-017,
   README "Runtimes", "Security model").
4. **Owners never touch each other's runners.** Containers carry an owner key
   (`profile/scale set`); list, adopt and remove filter by it, and removal of a
   foreign container is refused (GHA-002).
5. **A runner gets cached registry content only after the upstream accepted
   that runner's own credentials** (per-runner token) (GHA-006, GHA-010).
6. **Runners reach the internet and DNS, nothing else** on the host or its
   networks, except `network.allow` entries, the registry cache port and the
   DNS forwarder port (53/udp+tcp on the bridge IP); the firewall is applied
   gap-free (GHA-009, GHA-018). Open: daemons sharing a runner network can
   overwrite each other's rules (GHA-015; the DNS rule is drift-checked).
7. **Least privilege.** Root only for setup; then the daemon runs as `user:`
   with exactly the capabilities per-job volumes need, `no_new_privs`, reduced
   bounding set (GHA-009). With runtime `host` the root parent stays and
   serves only a closed set of runner-start operations (mount the runner's
   root, start/stop its unit, by runner name; paths built by the parent)
   over a socket pair the child inherited; nothing else can reach it
   (GHA-026).
8. **Profiles may only tighten the root.** Ceilings only go down, floors only
   up; `0 = unlimited` ceilings can't be escaped; global keys are root-only
   (GHA-002, GHA-011).
9. **Config semantics are identical across file, flags and env**; unknown and
   removed keys are errors, removed keys name their replacement (GHA-011).
10. **No guarantee = no change.** Without `runner.resources.min` nothing is
    booked; admission never stops a running job (GHA-011).
11. **Unknown is not zero.** Metrics leave a series out rather than invent a
    value (GHA-008, GHA-013).
12. **Shared volumes break job-to-job isolation** (`volumes.shared` is shared by
    concurrent and later jobs): trusted workloads only; don't execute cached
    artifacts in release jobs without verification (README "Volumes").
13. **The DNS forwarder never changes what a name resolves to per runner**:
    upstreams and cache are host-wide; a runner's address (fakeable from
    inside the job) only selects its AAAA policy and metrics labels. Never a
    partial answer; a lost A lookup is SERVFAIL, not IPv6 alone (GHA-018).
14. **Only the daemon knows the runner network**: services listen where it
    announces (`listen: auto`, the gateway IP); an explicit listen must be
    that IP or the daemon refuses to start (GHA-020).
15. **Config reload never touches a running job.** A reloaded value applies
    to the next decision or the next runner; running runners keep the
    template they started with. Every option has a reload class (live,
    profile, restart; test-enforced); restart-class keys restart gracefully
    and busy runners are adopted. A config that doesn't resolve is not
    applied. `config.*` (source, interval) is CLI/env only, the source's
    secret never comes from a document, and the source URL can't leave
    `config.src.origins` (GHA-029, CFG-001).
16. **A cloned volume's base changes only from trusted, finished jobs.**
    Every runner writes only to its own clone; a clone becomes the next base
    only when its job's completion was reported, it matches a `refresh.when`
    rule evaluated on driver facts (never job-supplied data; ref facts come
    from the CI system's API, and an unknown fact never matches), and its
    container is confirmed gone. A new base becomes visible no sooner than
    `refresh.interval`; running runners keep the clone they started with.
    A cloned volume is a generic volume (any name, path, count); nothing in
    its setup knows what it holds. Below a free-space reserve no clone is
    made and the profile's jobs wait; the slack is never used (GHA-032).

## Layout (ports and adapters)

| Ring | Packages |
|---|---|
| Core policy | `internal/scaler` (scaling, budget, admission ledger, job lifecycle), `internal/ci` (driver port + registry) |
| Config | `internal/config` (option table: single source for defaults, flags, env, schema, help; reload classes `reload.go`; effective tree `tree.go`) and `internal/configuration` (document layer, reload, git source; rfc CFG-001; its own notes in [docs/configuration-lib/](docs/configuration-lib/)) |
| Privilege separation | `internal/privhelper` (closed command set, validation, socket-pair transport; served by `internal/runtime/host.Serve` in the root parent, rfc GHA-026) |
| Adapters | `internal/driver/github`, `internal/runtime` (`Backend` port, registry, capabilities, `RunnerSpec`, optional abilities, rfc GHA-022) with backends `internal/runtime/docker` (`sysbox-runc`, confined `runc`) and `internal/runtime/host` (`host`: overlay root, holder netns, systemd unit, `sandbox` helper; rfc GHA-017), `internal/regcache`, `internal/dnsfwd` (runner DNS forwarder; `Exchanger` and `AAAAPolicy` strategies), `internal/rebind` (services bind where the daemon announces, rfc GHA-020), `internal/netfw`, `internal/slices`, `internal/diskimg` (images on loop devices with direct I/O; file-system registry: ext4, btrfs), `internal/clonevol` (cloned volumes: base slots, clones, promotion; `Backend` = `Snapshotter` + `Accounting`, backend registry: btrfs, zfs; rfc GHA-032), `internal/privdrop`, `internal/resources`, `internal/metrics`, `internal/brand` (every external name, current and pre-1.0.0; rfc RBX-001), `internal/hostpaths` (keeps the 0.2x host directories on upgraded hosts) |
| Wiring | `cmd/runbox` (`daemon` struct: profiles, shared budget/ledger/cache link; config reload: `reload.go` resolve+publish, `supervisor.go` per-profile start/stop/live update, `reloadwire.go` triggers, `parentwatch.go` + `docsource.go` the source and the `user:` parent side, rfc GHA-029) |
| Test fakes | `internal/testutil` (never imported by production code) |
| Tools | `cmd/docker-credential-gha` (in the runner image), `cmd/sizecaps`, `cmd/covergate` (CI gates), `cmd/labelprobe`, `cmd/volprobe` (manual diagnostics) |
| Other | `image/` runner image, `deploy/` install scripts + systemd units, `examples/` (validated by tests), `config.schema.json` (generated), `docs/spikes/` live-check scripts and results |

Extension points: a new CI system is a driver registering with `ci.Register`
(GHA-002); a new runtime is a `runtime.Backend` package registering with
`runtime.Register` and declaring its `Capabilities` (GHA-022, GHA-003); a new config
key is one entry in its `internal/config/options_*.go` group plus its reload
class in `internal/config/reload.go` (a test fails until it has one); a new
config source type registers with `configuration.RegisterSource` (CFG-001).

## Commands

Run at the repository root; the [Makefile](Makefile) is authoritative.

```bash
make gate        # everything CI enforces:
make test        #   go vet (linux + darwin) and go test -race
make sizecaps    #   size caps (DEVELOPMENT.md §2.6); exceptions with reasons in sizecaps-exceptions.txt
make cover       #   race tests with coverage: total >= 80%, per package >= 80% unless coverage-floors.txt gives a reason
make ci          # what CI runs: vet, sizecaps, cover (the suite once, race + coverage)
make schema      # regenerate config.schema.json (CI fails if stale)
make build       # bin/runbox
make binaries    # release binaries for PLATFORMS, no tests (`make dist-all` = test + binaries)
make image       # runner image
make lint        # shellcheck deploy/, image/, examples/
```

Live checks needing root, Docker, Sysbox, iptables or GitHub are scripts under
[`docs/spikes/`](docs/spikes) with recorded results, linked from each RFC.

## Roadmap and release

- Scope and order: the RFCs in [`rfc/`](rfc) (backlog, wip, archive).
- Release: bump [`VERSION`](VERSION) (SemVer) on `main`; the `release`
  workflow tests, runs the gates, builds and pushes the runner image and
  binaries, and tags `v<version>` (README "CI/CD and versioning"). Versions up
  to 0.23.0 were tagged `gha-scaleset-v<version>` in lib-devops; their tags did
  not move with the history (they point at lib-devops commits). Next: 1.0.0
  (GA), see PROGRESS.md.

## Keeping this file current

Update it when runbox's architecture, invariants, layout, commands or release
process change, in the same change as the code.
