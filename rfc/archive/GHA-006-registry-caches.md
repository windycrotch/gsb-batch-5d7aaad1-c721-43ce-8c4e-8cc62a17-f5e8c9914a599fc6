---
id: GHA-006
title: Registry gateway - caching pull-through for public AND private images, per-runner access
state: DONE
owner: "dit-darius"
priority: medium
depends: []
created: 2026-11-05
found-in: design discussion "preserve docker image cache across CI runs"; routing, zot, footprint and gateway spikes in Sysbox runners on bbb-invoices (2026-11-05)
---

# GHA-006 — Registry gateway

## Context

Every runner starts its own `dockerd` from an empty `/var/lib/docker` and is
deleted after one job, so every job pulls every image again. Private images
are the main reason to cache: they are pulled on every job, and with the
"one shared credential" model a cache would leak them to every runner.

Today (0.2.x): `runner.registryMirror` (one URL, Docker Hub only) plus a
hand-started `registry:2` (`deploy/registry-mirror/compose.yml`). Not enabled
on bbb-invoices.

## Goal

1. Image pulls in runners go through one local **registry gateway** for every
   registry the operator enables, transparently (no job changes for plain
   pulls, builds and `container:`/`services:`).
2. **Private images are cached**, and a runner gets cached content only after
   proving, with **its own job's credentials**, to the upstream registry that it
   may read that image. Credentials stay per job (GitHub secrets, BYOK).
3. A gateway outage never breaks a job (it falls back to the upstream registry).
4. Storage is bounded in MB with configurable eviction.
5. The gateway runs unprivileged, without Docker access.

## Scope

In: the gateway service (`gha-scaleset gateway`), the in-image credential
helper and mirror config, daemon integration (runner tokens, registration,
firewall), config/schema, storage cap + eviction, metrics, docs.

Out: per-profile networks (GHA-003); keeping whole `/var/lib/docker` between
jobs; BuildKit layer cache (`--cache-to/from`, workflow concern); push through
the gateway; Podman/other clients.

## Evidence (spikes 2026-11-05)

All under [`tools/gha-scaleset/docs/spikes/`](../../docs/spikes/).

### A. Which client config each pull path honours

[`registry-mirrors-2026-11/mirrortest.sh`](../../docs/spikes/registry-mirrors-2026-11/mirrortest.sh),
Docker 29.9.2, containerd image store:

| Pull path | `daemon.json` `registry-mirrors` | `/etc/docker/certs.d/<registry>/hosts.toml` | `buildkitd.toml` |
|---|---|---|---|
| `docker pull/run/create`, `services:`, `container:` | docker.io only | any registry, no restart needed | — |
| `docker build` (default builder) | docker.io only | any registry (counted with HEAD; first count missed it) | — |
| buildx docker-container (`setup-buildx-action`) | ignored | ignored | any registry |
| mirror URL with a path (`/v2/r/<tok>/<registry>`) | **path dropped** | kept with `override_path = true` | kept |

Docker never sends the job's registry login to a mirror (it stores logins per
host; tested with Basic and Bearer challenges): a mirror can't see who is
pulling, so credentials must reach the gateway another way (§3).

### B. Engines evaluated and rejected

- **zot v2.1.23**: ignores the `ns=` hint; one instance with several upstreams
  served a planted image from an earlier upstream under a later upstream's
  name (image substitution); two instances can't share storage; ~150–190 MiB
  RSS; one of four parallel cold pulls hung.
  [`zottest.sh`](../../docs/spikes/registry-mirrors-2026-11/zottest.sh).
- **distribution (`registry:2/3`) pull-through**: small (~20–50 MiB) and
  reliable, but one shared upstream credential and no per-client access
  decision, so it can't cache private images safely.
  [`footprint-registry2-2026-11-05.txt`](../../docs/spikes/registry-mirrors-2026-11/footprint-registry2-2026-11-05.txt).

### C. Gateway prototype (the design below)

[`registry-gateway-2026-11/`](../../docs/spikes/registry-gateway-2026-11/):
~450-line Go gateway on `go-containerregistry` v0.22.1 + ~200-line credential
helper; two real Sysbox runners (`bbb-gha-runner:0.2.1`) on `gha-ci`; a fake
Basic-auth private registry and a **real private GHCR package**
(`ghcr.io/bigbadbyte/lib-devops/devops-tools:0.1.2`, 14 layers).
[Results](../../docs/spikes/registry-gateway-2026-11/results-bbb-invoices-2026-11-05.txt):

| # | Check | Result |
|---|---|---|
| 1 | `docker login` in a job relays creds to the gateway | ok |
| 2 | private image via gateway; second pull | ok; 3/3 blobs from cache |
| 3 | runner B without creds pulls same private image | refused (upstream 401) |
| 3b | B requests a cached private blob by digest | refused (401) |
| 3c | unknown runner token | refused (401) |
| 4 | public ghcr image A then B | B: own manifest check, blobs from cache |
| 5 | `docker build FROM` private image (default builder) | ok |
| 5b | buildx + `buildkitd.toml` mirror with path | ok |
| 6 | runner-style `docker --config <dir> login` (`container:`/`services:`) | relayed |
| 7 | gateway stopped: private pull | falls back to upstream with job creds |
| 8 | real private GHCR image; second pull; runner B | ok; **14/14 blobs from cache**; B refused |
| 9 | secrets in gateway log or cache | none |

Pull time (real image, 495 MB): 25 s cold, 19 s from cache; most of a pull is
unpacking inside the runner. The cache mainly saves bandwidth and upstream
quota.


### D. Live test of the implementation (2026-11-06)

The real `gha-scaleset gateway` (running as `nobody`, 300 MiB hard cap) and
the real runner image (credential helper and `gha-registries` from the
image), on bbb-invoices, scratch ports;
[`livetest.sh`](../../docs/spikes/registry-gateway-2026-11/livetest.sh),
[results](../../docs/spikes/registry-gateway-2026-11/livetest-results-bbb-invoices-2026-11-06.txt):
login relayed; private image cached and re-served; runner B refused (incl. a
cached blob by digest); public `busybox` (docker.io) and ghcr images shared from
cache; `docker build` and buildx with the image's `buildkitd.toml`; `sudo
gha-registries off` bypass; gateway down → fallback with job creds; restart
rebuilds the index; real private GHCR package pulled by A, refused to B;
sweeper evicted down to low water; no secrets in log/cache; unregistered
token → 401.

Bugs found by the live test, fixed before release:
- **BuildKit adds `/v2` to a mirror's path itself** (containerd's
  `hosts.toml` with `override_path` does not). `buildkitd.toml` mirrors are
  rendered as `<gw>/r/<tok>/<registry>`; the spike's buildx check had hidden
  this because its test registry answered both paths.
- **Fallback needs the right scheme for the upstream.** The `server =` line in
  `hosts.toml` is what containerd falls back to when the gateway is down; it
  is now `http://` for private/loopback addresses (self-hosted registries),
  `https://` otherwise.

## Design

### 1. Shape

```
runner (Sysbox)                                   host
┌─────────────────────────────┐                   ┌──────────────────────────────┐
│ dockerd / BuildKit          │  /v2/r/<tok>/<registry>/<repo>/...  │ gha-scaleset gateway          │
│  certs.d/<reg>/hosts.toml ──┼──────────────────▶│  (user gha-gateway, no docker)│──▶ upstream registries
│  buildkitd.toml             │                   │  cache dir (size-capped)      │    (with THAT runner's creds)
│ docker-credential-gha ──────┼── POST creds ────▶│  per-runner creds in memory   │
└─────────────────────────────┘                   └──────────────▲───────────────┘
                                                                 │ unix socket: register/unregister runner
                                                      gha-scaleset daemon
```

- **One gateway process** (`gha-scaleset gateway`, own systemd unit), one
  port on the `gha-ci` gateway IP, every registry and every runner.
- Mirror URL per runner and registry:
  `http://<gw-ip>:<port>/v2/r/<runner-token>/<registry>`; the registry comes
  from the path, written by gha-scaleset, never guessed (§B).
- Runner token: 256-bit random, created by the daemon per runner, registered
  with the gateway over a **unix socket** (control API), revoked when the
  runner is removed. Unknown or revoked token: 401.

### 2. Access decision (the core rule)

For every request, the gateway acts **as that runner**:

- **Manifest by tag**: `HEAD` upstream with the runner's credentials (or
  anonymously). Upstream's status is returned as-is (401/403/404). On success
  the gateway learns the current digest (no stale tags) and records a
  per-runner grant for that digest.
- **Manifest by digest**: same `HEAD` check (cheap); then body from cache or
  `GET` upstream.
- **Grant propagation**: once a manifest body is known, every digest it
  references (config, layers, child manifests of an index) is granted to that
  runner for that repository.
- **Blob**: served from cache **only if granted to that runner for that
  repository**; otherwise fetched upstream with the runner's credentials
  (which is itself the access check), streamed to the runner, verified by
  hash, stored.
- No "private" flag exists or is needed: the upstream registry decides access
  on every manifest request; cached bytes are only an optimisation behind
  that decision. Anonymous runners get exactly what anonymous upstream access
  allows.

Consequences: a cache hit costs one `HEAD` upstream per tag pull (Docker Hub:
HEAD is not counted as a pull); a runner can never get content it couldn't
pull directly; revoking a token upstream takes effect on the next pull.

### 3. Credentials (job-level, BYOK)

- The runner image ships `docker-credential-gha` and sets
  `"credsStore": "gha"` in the runner user's `~/.docker/config.json`.
- On `store` (every `docker login`, `docker/login-action`, the runner's own
  `docker --config <dir> login` for `container:`/`services:`, ECR via
  `get-login-password | docker login`) it stores locally (so direct pulls work)
  and relays `{registry, username, secret}` to the gateway with the runner
  token. `erase` (logout) relays a delete.
- Gateway URL and token come from `~/.config/gha/gateway.env` (0600, runner
  user), written by the entrypoint (spike: env vars are not passed to every
  helper invocation).
- Gateway keeps credentials **in memory only**, per runner, dropped on runner
  unregistration, never logged, never written to disk. Gateway restart: runners
  fall back to upstream until their next login (acceptable; documented).
- Relay failure never fails `docker login` (logged in the helper's log).
- Not covered (documented): logins that bypass the Docker credential store
  (hand-written `config.json` `auths`, other tools); they still work, uncached.

### 4. Client config rendered in the runner

For each enabled registry `R` (from config, §6):
- `/etc/docker/certs.d/<R>/hosts.toml`:
  `[host."http://<gw>/v2/r/<tok>/<R>"]`, `capabilities = ["pull","resolve"]`,
  `override_path = true` (docker.io too; `registry-mirrors` is not used, §A).
- `/etc/gha-scaleset/buildkitd.toml` with `mirrors = ["<gw>/v2/r/<tok>/<R>"]`
  and `http = true` for the gateway; workflows using `setup-buildx-action`
  add `buildkitd-config: /etc/gha-scaleset/buildkitd.toml` (README).
- Plain `http` to the gateway on the isolated `gha-ci` bridge (runner tokens
  and relayed credentials cross only that bridge). TLS with a generated CA is
  a later option.

### 5. Storage, cap, eviction

- Content-addressed store: `blobs/sha256/<hex>`, `manifests/sha256/<hex>`
  (+ media type), written via temp file and hash check, so partial or
  corrupt objects are never served.
- Index (in memory, rebuilt from disk at start): size, stored-at, last-used.
- Limit (MB). Default **`min(50 GiB, 30 % of the filesystem, 50 % of its free
  space at first start)`**; every candidate and the winner are logged; a
  configured value always wins.
- `cap: hard` (default): storage is an ext4 image of exactly the limit,
  loop-mounted at the cache path (created once by a root `ExecStartPre=+`;
  `preallocate: true|false`). Disk can't exceed it; when full, new blobs are
  streamed without being stored. `cap: soft`: plain directory, enforced by
  the sweeper only.
- Sweeper every `sweepInterval` (default 5 m): above `highWater` (90 %)
  evict to `lowWater` (80 %) by `evict: lru|oldest|ttl` (default `lru`);
  `ttl` evicts objects older than `maxAge`; `exclude` regexes on
  `<registry>/<repo>` are never evicted. Blobs being served are skipped.
  Manifests are tiny and kept until their last blob is evicted.
- Garbage: blobs not referenced by any cached manifest and unused for
  `maxAge` are removed.

### 6. Configuration

```yaml
gateway:                         # root only (one per host)
  enabled: true
  listen: 10.213.0.1:5500        # gha-ci gateway IP
  control: /run/gha-scaleset/gateway.sock
  dir: /srv/gha/cache            # cache root
  storage:
    limit: ""                    # e.g. 50GiB; empty = default rule (§5)
    cap: hard                    # hard | soft
    preallocate: false
    image: /srv/gha/cache.img    # backing file for cap: hard
  eviction:
    strategy: lru                # lru | oldest | ttl
    highWater: 90
    lowWater: 80
    sweepInterval: 5m
    maxAge: 720h                 # for ttl and unreferenced blobs
    exclude: ['^docker\.io/library/(alpine|busybox)$']
  upstreamTimeout: 30s
  anonymous:                     # optional shared creds for ANONYMOUS runners (off)
    docker.io: {usernameFile: "", passwordFile: ""}

runner:
  registries: [docker.io, ghcr.io, quay.io, public.ecr.aws]   # routed through the gateway
  # private ECR/other hosts: add them here; jobs log in as usual

aux:
  upstream-only:
    runner: {registries: ~}      # no gateway at all for this profile
```

- `runner.registries` is a free override per profile; `~` = direct to
  upstream. Registries not listed go direct.
- *(Removed by GHA-007, kept here as history.)* `gateway.anonymous.<registry>`: credentials used **only** when the runner
  has none for that registry (raises Docker Hub limits); off by default,
  explicit opt-in, documented as shared by every runner.
- `runner.registryMirror` (0.2.x) is still accepted; with `gateway.enabled`
  it's a config error to set both.
- Schema, flags/env, `-print-config`, `-h`, `99-advanced.yaml`.

### 7. Per-job bypass

- Per profile: `runner.registries: ~` (select with `runs-on`).
- Per job: `sudo gha-registries off|on|show` in the image: removes/restores
  the gateway entries in `certs.d` and `buildkitd.toml`. `hosts.toml` is read
  per pull, so no dockerd restart is needed for plain pulls (spike row C);
  buildx builders created afterwards pick it up.

### 8. Processes, users, privileges

| Component | User | Docker | Capabilities | Notes |
|---|---|---|---|---|
| gateway | `gha-gateway` (system user) | no | none | `ProtectSystem=strict`, `PrivateTmp`, `NoNewPrivileges`, `ReadWritePaths=<dir>`, `RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX`, memory limit |
| cache image mount | root | — | — | `ExecStartPre=+` in the gateway unit (cap: hard only) |
| daemon | as today (root; non-root is GHA-007) | yes | — | talks to the gateway control socket |

The gateway parses untrusted input from every runner and holds job
credentials, so it is the least privileged component. Daemon and gateway
restart independently: a daemon restart doesn't drop gateway state; a
gateway restart re-registers live runners (daemon pushes the current token
set on reconnect) but drops relayed credentials (§3).

### 9. Firewall

`setup-network.sh` opens exactly the gateway port on the gateway IP for
`gha-ci` (replaces `GHA_MIRROR_PORT`). Nothing else on the host becomes
reachable.

### 10. Observability

Metrics (gateway, own `/metrics` on the control side): requests by
registry/kind/result, cache hits/misses/bytes, upstream requests by method and
status, refused (401/403/404) counts, relayed credentials (count only),
storage used/limit, evictions, stored-without-cache (full), upstream latency,
active streams. Daemon `-check` probes the gateway and pulls a tiny known
image per enabled registry through it with a timeout.

### 11. Failure modes

| Failure | Effect on jobs |
|---|---|
| gateway down | containerd falls back to upstream with job creds (spike 7) |
| upstream down | same as without a gateway (manifest checks fail) |
| cache full (hard) | streamed without storing |
| corrupt blob on disk | hash mismatch → not served, re-fetched |
| runner token unknown (e.g. gateway restarted before re-registration) | 401 → fallback to upstream |

## Acceptance criteria

- [x] Routing spike, engine evaluation (zot, distribution), gateway spike with
      a real private GHCR image (§Evidence A–C).
- [x] `internal/gateway`: HTTP API, per-runner upstream auth, grant model,
      streaming with hash verification, content-addressed store, index rebuild.
- [x] Control API on a unix socket (register/unregister/sync/stats);
      credential relay endpoint.
- [x] Storage: default limit rule with logged decision, hard/soft cap, image
      file helper, sweeper (lru/oldest/ttl, water marks, exclude, interval),
      unreferenced-blob GC.
- [x] `docker-credential-gha` in the runner image; `gha-registries
      render/off/on/show`; entrypoint wiring; image tests.
- [x] Daemon: per-runner tokens, register before start, unregister after
      confirmed removal, re-register on adopt, 30 s re-sync, `-check` probe.
- [x] Config `gateway.*`, `runner.registries`, `gateway.anonymous` (opt-in);
      schema, flags/env, `99-advanced.yaml`.
- [x] `deploy/`: hardened `gha-gateway.service`, `install-gateway.sh`,
      `gateway-storage.sh`, firewall port.
- [x] Tests: unit + race (fake registries: open, Basic, Bearer), live test on
      bbb-invoices (§D) incl. a real private GHCR package.
- [x] Deployed on bbb-invoices (0.3.0, 2026-11-06): smoke test through the
      gateway, cache hits on the second pull.
- [x] README "Registry gateway".
- [x] VERSION 0.3.0 (+ 0.3.1 deploy fixes).

Follow-ups (2026-11-06 review), moved to new tickets:
- [GHA-007](GHA-007-gateway-outages-cap-metrics.md): serve cached
  public images during upstream outages (found: cached pulls return 502 when
  the registry is unreachable); exact cap (found: a single large blob or
  concurrent downloads overshoot); gateway series in the daemon's
  `/metrics`; **`gateway.anonymous` removed** (decided: unnecessary).
- [GHA-009](GHA-009-root-setup-then-drop-privileges.md): disk-image
  caps created by the daemon's root phase (not enabled on bbb-invoices yet).
- ECR end-to-end with real keys: reminder recorded in GHA-009.

## Validation

- Unit + race in CI; integration spike script on bbb-invoices with scratch
  ports; real private image test needs a read-only token (not stored in the
  repo or on the server after the run).
- ECR with read-only keys (open, see GHA-009 reminder). Docker Hub with
  shared credentials: dropped (GHA-007).

## Completion
- Commit/PR: fe21994, 5f4db47, 70c1bb0, 2e6a270, 5ee7775 (0.3.0), 3362fb7 (0.3.1)
- Date: 2026-11-06
- Notes: bbb-invoices runs gha-gateway (user gha-gateway, /srv/gha/cache,
  50 GiB hard cap, registries docker.io, ghcr.io, quay.io, public.ecr.aws) and
  gha-scaleset 0.3.0. Deploy found three unit issues (cache dir must exist
  before the sandbox is set up; denied syscalls must return EPERM; binary must
  live outside /home under ProtectHome), fixed in 0.3.1. The live test found
  two client bugs (BuildKit mirror path; fallback scheme for LAN registries),
  fixed before 0.3.0.
