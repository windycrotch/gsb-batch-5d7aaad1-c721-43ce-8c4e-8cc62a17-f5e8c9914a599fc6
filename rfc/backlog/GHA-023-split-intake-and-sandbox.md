---
id: GHA-023
title: Split gha-scaleset into two tools - a CI adapter and a sandbox host - with a neutral SandboxJob spec and per-job overrides
state: TODO
owner: ""
priority: medium
depends: [GHA-017]
created: 2026-11-12
found-in: design discussion 2026-11-12 - runtimes (GHA-017/GHA-003) and CI drivers (GHA-002) are two independent axes
---

# GHA-023 — Split into a CI adapter and a sandbox host

## Context

`tools/gha-scaleset` grew two independent extension axes:

| Axis | Port | Registered implementations | Planned |
|---|---|---|---|
| Where jobs come from | `ci.Driver` / `ci.Pool` (`internal/ci/ci.go`) | `github` (`internal/driver/github`) | GitLab, Jenkins, Bitbucket, custom (GHA-002) |
| Where jobs run | `runtime.Backend` + capabilities + optional abilities (`internal/runtime/backend.go`, GHA-022) | `sysbox-runc`; `runc`, `host` in GHA-017 | kata, microvm, kvm, chroot-style sandbox (GHA-003) |

Most of the code is not tied to either the CI system or the runtime, and it
belongs to the host that runs the jobs:

- registry cache (`internal/regcache`)
- DNS forwarder (`internal/dnsfwd`)
- firewall (`internal/netfw`)
- cgroup slices (`internal/slices`)
- disk images (`internal/diskimg`)
- privilege drop (`internal/privdrop`)
- resource sampling (`internal/resources`)
- volume staging and live mounts (`internal/runtime/repovol*`, `stage*`)
- admission (`internal/scaler/admission*.go`, `budget.go`)

Today all of that is imported only from `cmd/gha-scaleset`. The scaler imports
just `ci`, `runtime` and `metrics`. So the seam already exists in the code; it
is not yet a process or release boundary.

Decisions taken by the owner:

1. **(2026-11-12) Two projects**, not just two modules in one binary.
2. **(2026-11-12) Same repository.** Separate tools under `lib-devops/tools/`,
   each with its own VERSION, release workflow, tags, images and artifacts.
3. **(2026-11-12) A sandbox-specific job spec** (`SandboxJob`, §9) is the one
   format between the tools. The adapter translates CI-specific configuration
   into it, which also allows per-job overrides. The spec and the overrides
   are in **this** RFC, not a separate one.
4. **(2026-11-13) Names:** the tools are **`sandbox-hub`** (the sandbox host)
   and **`sandbox-adapter-ci`** (the CI frontend). Terminology: the per-job
   unit is always a **sandbox**; "runner" only ever means a CI agent (actions
   runner, gitlab-runner), spelled out where it matters.
5. **(2026-11-13) The hub owns the sandboxes:** profiles (runtime, isolation,
   image, resources, limits, names, lifetimes, volumes, registries, DNS) are
   hub-side. The adapter is merely a frontend to the hub's API: CI
   connection, routing labels, translation. Numbers it must tell the CI
   system (e.g. a scale set's `maxRunners`) it reads from the hub API, not
   from its own config.
6. **(2026-11-13) Images:** the hub builds and releases the base image (the
   nested-dockerd image). CI agents are delivered as a read-only mount the
   hub attaches, not as per-driver images. The adapter may override the
   image through the job spec, bounded by the profile (§3).
7. **(2026-11-13) No reimplemented CI engines:** the official CI agents stay
   the executors of each system's job format (§6). We never talk to
   CI-internal job APIs ourselves.
8. **(2026-11-13) New RFC prefix `SBX`** for both tools, distinguished by a
   `tool:` front-matter field (`hub` | `adapter-ci` | `both`). `GHA` remains
   the prefix of gha-scaleset-era tickets (§7).

## Goal

1. **Adapter tool `sandbox-adapter-ci`:** a thin frontend. It talks to CI
   systems through drivers, translates CI events and job metadata into
   `SandboxJob` documents (§9), registers single-use agents and reports job
   lifecycle. It holds the CI credentials. It owns no sandbox state. It
   needs no root, no Docker and no host networking.
2. **Hub tool `sandbox-hub`:** owns the host and the sandboxes. It provides
   these through one versioned local API:
   - sandbox **profiles** (runtime + isolation + image + resources + limits +
     volumes + network/DNS policy)
   - admission against host capacity
   - the caching layers (pull-through registry cache; registry-backed buildx
     cache per GHA-027; later others)
   - filesystem passthrough volumes
   - firewall
   - metrics of what runs
3. Adding a CI system touches only the adapter. Adding a runtime touches only
   the hub. Neither change edits the other tool.
4. Existing deployments (bbb-invoices, unus-ztna-runner-linux-1) migrate with
   a documented, tested procedure. Running jobs are drained, never killed.
5. Every sandbox request is a `SandboxJob` document with a published schema
   (§9). The adapter drivers translate CI-specific configuration into it, so
   the hub never sees CI-specific formats. A saved spec can be validated
   and replayed without a CI system.
6. Jobs can override sandbox settings, but only inside bounds the admin sets
   per profile, and only from trusted sources (§10). Overrides never weaken
   isolation unless the profile allows it.

## Scope

**In scope:**
- the split
- the API between the tools (v1)
- the config split and its migration
- the image split (hub base + agent mount)
- releases and deploy units
- moving open RFCs to the tool they belong to
- the new RFC prefix
- the `SandboxJob` spec, its schema and the `validate`/`run` subcommands (§9)
- per-job overrides: bounds per profile, trusted sources per driver, merge
  order (§10). Sources that need `exec` mode are reserved until §6's exec
  RFC.

**Out of scope:**
- new CI drivers (GHA-002)
- new runtimes (GHA-003)
- the `exec` execution mode itself (§6; reserved here, designed separately)
- hub and adapter on different hosts (a remote API with authentication)

The v1 API is local-only, but must not prevent that later.

## Design notes

### 1. Responsibilities

| Concern | Adapter (`sandbox-adapter-ci`) | Hub (`sandbox-hub`) |
|---|---|---|
| CI credentials (GitHub App key, tokens) | **owns**, never passed to the hub except as the opaque agent registration env | never stores them |
| Demand, job acceptance, retries | **owns** | — |
| Labels / routing, runner groups | **owns** | — |
| Agent registration (JIT config etc.) | **owns** | passes the env into the sandbox |
| Runner-count limits (`maxRunners`) | reads them from `GET /v1/profiles` | **owns** (quota per client/profile) |
| "Can this host take one more of profile X?" (CPU/memory guarantees, disk, priority, `maxWait`) | asks | **owns** (admission moves here from `internal/scaler`) |
| Runtime choice, `allowedRuntimes`, isolation | names a profile | **owns** |
| Sandbox image | bounded override via the job spec (§3) | **owns** the base image and the per-profile allow-list |
| Volumes: shared / repo / workflow | sends neutral job metadata | **owns** mapping and mounting |
| Registry cache, buildx cache (GHA-027), per-sandbox tokens, login relay | — | **owns** (the GHA-015 token sync between daemons becomes one owner per host) |
| DNS forwarder, firewall, IPv6 policy | — | **owns** |
| Idle timeout / max lifetime | requests (per pool) | enforces, capped by the profile |
| Sandbox lifecycle, adoption after restart | adopts its own via `List(owner)` | **owns** |
| Metrics | demand, acceptance, queue and startup latency, per driver/pool | capacity, admission, runtime, resources, cache, DNS, per sandbox |
| Privileges | runs as an unprivileged user | root phase + privilege drop, as today |

**Security gain:** the CI credentials leave the process that has root on the
host.

### 2. API v1 (hub side, consumed by the adapter)

- **Transport:** HTTP+JSON over a unix socket, the same style as the existing
  control sockets (`internal/rebind`, `PUT /listen`).
- **Version:** in the path (`/v1`). The Go types live in a small module
  (`tools/sandbox-hub/api`) that the adapter imports, with a `replace`/
  `go.work` inside the repo. The API is a versioned public interface
  (AGENTS.md §4.5).
- **Access:** one socket per adapter client. A per-client entry in the hub
  config lists the profiles that client may use and gives the `owner` name it
  is bound to. The client can't choose its own owner.

| Call | Purpose |
|---|---|
| `GET /v1/profiles` | profiles visible to this client, their capabilities (from `runtime.Capabilities`), quota and current headroom. The adapter reports the CI-side `maxRunners` from this |
| `POST /v1/sandboxes` body: a `SandboxJob` (§9) | resolve against the profile bounds (§10), then admission, then start. `201 {handle, resolved}`; `422` when the spec is outside the bounds (lists every violation); `429 {reason, retryAfter}` when admission says no (not an error) |
| `PUT /v1/sandboxes/{h}/job` body: the `job` and `live` parts of a `SandboxJob` | job started: the job's identity, live volume mounts, per-run metric labels, cache/DNS policy. Neutral fields only; the adapter's driver computes `workflowKey` (GHA-002 §1). Start-time fields are rejected here (`422`) |
| `DELETE /v1/sandboxes/{h}` | stop and remove (owner-checked, as `Lifecycle.Remove` today) |
| `GET /v1/sandboxes` | inventory for adoption after either side restarts |
| `GET /v1/events` (SSE) | `exited`, `phase` (prep phases from `/run/gha-phases`), `evicted`. Replaces the in-process `Wait` |

**Failure semantics:**
- When the hub is down, the adapter stops accepting jobs. It does not
  deregister pools.
- When the adapter is down, sandboxes keep running. Idle ones expire by
  `lifetime.idle`, and the next adapter reconciles through
  `GET /v1/sandboxes`.

### 3. Images: hub base + agent as a mount

- **Base image, owned by the hub:**
  `ghcr.io/<owner>/lib-devops/sandbox-hub-base:<v>` — the nested-dockerd
  image. It contains:
  - private dockerd
  - tini
  - the login relay (`docker-credential-gha watch`, renamed)
  - the registry/DNS env handling
  - the job-started hook
  - the confine step (GHA-017)
  - a `docker-container` buildx builder created at startup (GHA-027)
  - an entrypoint that execs a command from the agent mount

  Contract label: `sandbox/v1`. Non-image runtimes (`host`, VMs) get the same
  base as a rootfs or disk image, built from the same Dockerfile (GHA-017
  already derives the `host` rootfs from the image digest).
- **Agent as a mount, supplied by the adapter:** the CI agent (actions
  runner, later gitlab-runner) is a directory the adapter stages; the hub
  mounts it read-only into the sandbox at a fixed path, and the entrypoint
  copies it to a writable location and execs it with the registration env
  (the actions runner writes next to its own binary — verify the copy step).
  The base image stays CI-neutral: adding a CI system needs an agent
  directory + driver (GHA-002), not a new image. The agent directory carries
  its contract marker (`<driver>/v1`), checked by the adapter.
- **Bounded image override:** a profile may list additional allowed images
  (`profile.images`). The job spec's `start.image` must be one of them;
  default is the profile's base image. An override can never name an image
  the profile didn't allow.

### 4. Config split

Each top-level key of today's `config.schema.json` goes to one side:

| Today | Goes to |
|---|---|
| `app`, `token`, `url`, `driver`, `name`, `labels`, `runnerGroup`, `minRunners`, `aux` (as pools) | adapter: `pools.<name>` |
| `maxRunners` | hub: quota per client/profile; the adapter reads it from the API |
| `runner.image` | hub: profile base image + `images` allow-list (§3) |
| `runner.idleTimeout`, `runner.maxLifetime` | adapter requests them; hub profile caps them |
| `runner.runtime`, `runner.allowedRuntimes`, `runner.resources`, `runner.priority`, `runner.network`, `runner.dns.*`, `runner.registries`, `runner.registryMirror`, `runner.namePrefix`, `volumes.*`, `limits`, `network.allow` | hub: `profiles.<name>` (+ root-only `allowedRuntimes`) |
| `host.*`, `registryCache.*`, `buildCache.*` (GHA-027), `dns.*` | hub |
| `metrics.*`, `logLevel`, `logFormat`, `user` | both (each has its own) |

**Adapter pools** name a hub profile:

```yaml
pools:
  bbb-ci:   { driver: github, url: ..., labels: [...], profile: default }
  payments: { driver: github, url: ..., labels: [trusted-nested], profile: trusted }
```

**Hub profiles** keep today's profile inheritance (root defaults +
per-profile overrides, root-only keys stay root-only).

### 5. Migration

- **Config:** a `migrate` subcommand (shipped by the hub, or a script, like
  `deploy/migrate-0.11.0.py`) turns one `config.yaml` into the adapter and
  hub configs. Each profile becomes one pool + one profile. The result must
  be equivalent: golden test over every file in `examples/`, with
  `-print-config` of both outputs compared field by field against the old
  one.
- **Containers:** the hub adopts existing runner containers by their current
  labels. The label keys are kept, or a read-both/write-new period is added,
  so the cutover needs no recreate. The fallback is a drain cutover:
  `maxRunners: 0`, wait, switch.
- **Deploy units:** `sandbox-adapter-ci.service` (unprivileged) and
  `sandbox-hub.service` (root phase + drop). `gha-registry-cache`,
  `gha-buildcache` (GHA-027) and `gha-dns` stay as separate services, now
  owned by the hub's deploy tarball.
- **The `gha-scaleset` name:** the last gha-scaleset release documents the
  move. No compatibility binary unless the owner asks for one.

### 6. Execution modes and job binding

Two questions decide how a CI system's jobs map onto sandboxes: **where the
agent runs**, and **whether one specific job is known before the sandbox
starts** (job binding).

- **Agent mode** (v1): the CI agent runs *inside* the sandbox and pulls its
  own job (today's model).
- **Exec mode** (reserved): the adapter drives a prepared sandbox from the
  outside — prepare → run script (streaming output, exit code) → cleanup.
  `SandboxJob.mode` exists in v1 but only `agent` is accepted; adding `exec`
  later must be additive (a new capability + endpoints; no v1 field changes
  meaning).
- **Job binding:** when the job (and its trusted metadata) is known at
  `POST` time, start-time per-job overrides are possible; without it, only
  per-pool settings and live overrides are (§10.3).

| CI system | Job binding | Mode | Notes |
|---|---|---|---|
| GitHub Actions (scale sets) | **no** — the JIT registration is for a runner; any idle runner of the set takes the next matching job | agent | start-time settings per pool (`runs-on`), as today |
| Buildkite | yes — an agent can be started for one specific job | agent | |
| Jenkins | yes, in practice — a cloud plugin can provision a node per build | agent (controller-driven) | the remoting protocol is proprietary; the official agent stays |
| Bitbucket runners | no (long-lived runners take whatever comes) | outside — the runner starts step containers on the sandbox's dockerd | verify before implementing |
| GitLab | custom executor: **yes** — job variables are known in `prepare` | exec | docker/k8s executors would be agent mode |
| custom intake (CLI, cron, webhook) | yes | exec | `SandboxJob` + a script; the simplest consumer of the hub |

**Decision (2026-11-13): no reimplemented CI engines.** The official agents
stay the executors of each system's job format: they implement the job
semantics (expressions, `uses:` actions, `services:`, env propagation,
caches, artifacts) and speak protocols that are private or undocumented
(GitHub's runner API, Jenkins remoting). Writing our own engines would mean
tracking every protocol and every feature forever, for marginal gain. Where a
system lets us bind jobs and drive steps (GitLab custom executor, per-build
nodes, our own intake), `exec` mode covers it — that RFC is separate.

**Job semantics the sandbox must respect:** one job = one sandbox = *all* its
steps. Steps of a job share the workspace, the filesystem, background
processes and the job's dockerd; nothing resets between steps. Between jobs
nothing is shared — state crosses only via persisted channels (CI cache,
artifacts, outputs, the repo). So a sandbox is created at job start, never
reset mid-job, and torn down at job end; parallel jobs (matrix builds,
several PRs) are fully isolated from each other. Live overrides (§10) are
therefore additive only.

### 7. Repository layout and releases

```
tools/sandbox-adapter-ci/   VERSION, go.mod, cmd/, internal/{ci,driver/*}, image/agents/<driver>/, deploy/
tools/sandbox-hub/          VERSION, go.mod, api/ (own module), cmd/, internal/{runtime/*,regcache,dnsfwd,netfw,...}, image/base/, deploy/
```

- **Workflows:**
  - `tools-sandbox-adapter-ci-{pr,release}.yaml`
  - `tools-sandbox-hub-{pr,release}.yaml`
  - the probe/bench workflows move with the code they test
- **Tags:** `sandbox-adapter-ci-vX`, `sandbox-hub-vX`. The immutable-release
  rules are the same as today.
- **Gate:** each tool keeps its own `make gate`, coverage floors and size
  caps. Shared helpers (`covergate`, `sizecaps`) move to a shared place, or
  are duplicated in this RFC and deduplicated later.
- **RFC prefix:** `SBX` for both tools, with a `tool:` front-matter field
  (`hub` | `adapter-ci` | `both`). `GHA` remains the prefix of
  gha-scaleset-era tickets; open ones get a note naming their successor tool:
  - hub: GHA-001, 003, 014, 015, 019, 024
  - adapter-ci: GHA-002
  - GHA-015 is mostly resolved by single ownership; re-check it after Phase B

### 8. Phases (each phase keeps a runnable, deployable tool)

| Phase | Result | Behaviour change |
|---|---|---|
| A — in-place seam | inside gha-scaleset, admission and everything in the "Hub" column moves behind a Go interface identical to API v1 (`sandbox.Service`), called in-process with a `SandboxJob` (§9) built from today's profile; config keys tagged adapter/hub in the option table; no `overridable` anywhere, so resolution is a no-op | none (goldens, `-print-config`, schema identical) |
| B — hub tool | `tools/sandbox-hub` with the API over a unix socket, base image, deploy units; gha-scaleset uses it through an HTTP client implementing `sandbox.Service` | process split; config migrated |
| C — adapter tool | gha-scaleset becomes `tools/sandbox-adapter-ci` (pools → profiles), agent staged as a mount (§3), own release | names, images, releases |
| D — cutover | migrate + deploy bbb-invoices (allowed), document the procedure for unus-ztna-runner-linux-1 (read-only for agents), archive gha-scaleset docs | operators switch |
| E — per-job overrides | `overridable` bounds in profiles, the GitHub override source (§10.3), `422` on violations, override metrics | opt-in per profile; profiles without `overridable` behave exactly as after D |

E can start once A is merged (resolution runs in-process too). Sources that
need `exec` mode are not part of E; they follow the §6 exec RFC.

### 9. `SandboxJob`: the neutral job spec

The one document the adapter sends and the hub accepts. It is YAML or JSON
with a JSON Schema published by the hub (`sandbox-hub -print-job-schema`,
shipped in the release like `config.schema.json`), and Go types in
`tools/sandbox-hub/api`.

```yaml
apiVersion: sandbox/v1
kind: SandboxJob
mode: agent                  # v1: agent only (§6)
profile: trusted             # admin-defined profile; bounds come from it (§10)
name: bbb-ci-7f3a            # sandbox name; the hub prefixes/validates it
pool: payments               # adapter pool, for metrics only
agent:                       # agent mode: what runs inside
  mount: /agents/github      # read-only agent dir staged by the adapter (§3)
  contract: github/v1
  env: { ACTIONS_RUNNER_INPUT_JITCONFIG: ... }   # opaque, never logged
start:                       # start-time fields: fixed once the sandbox exists
  image: ...                 # optional; must be in the profile's allow-list
  runtime: runc
  resources: { cpus: 4, memoryMB: 8192, diskMB: 20000, pids: 4096 }
  priority: 10
  lifetime: { idle: 10m, max: 2h }
  network: { dns: { aaaa: false } }
live:                        # live fields: may also be sent with PUT .../job
  volumes:
    - { kind: workflow, mountPath: /cache }
  registries: { private: true }
  metrics: { labels: { team: payments } }
job:                         # identity; set by the adapter from the CI API (§10.2)
  driver: github
  id: "123"
  owner: bigbadbyte
  repository: arx-nodes-monorepo
  workflowKey: [".github/workflows/tests.yaml"]
  runID: "456"
  event: pull_request
  ref: refs/pull/42/merge
  protectedRef: false
  fork: true
```

Rules:

- **One job, one sandbox, all its steps** (§6): the sandbox spans the whole
  job and is never reset between steps.
- **Two field kinds.** `start` fields need a new sandbox to change: image,
  runtime, resources, disk, network shape. `live` fields can change on a
  running sandbox: volumes, cache/DNS policy, metric labels, and later
  firewall rules. The kind is part of the schema (a `x-sandbox-apply:
  start|live` annotation). The hub rejects a start field sent to a running
  sandbox, never silently ignores it.
- **Omitted means "profile default".** A spec with only `profile`, `agent`
  and `job` is valid; that is what Phase A sends.
- **Resolution result.** `201` returns `resolved`: the full effective spec
  after defaults and overrides. It is logged at debug level without
  `agent.env`, and it is what `run` replays.
- **Tooling:**
  - `sandbox-hub validate [--profile P] spec.yaml`: checks the schema and,
    with a profile, the bounds. No side effects.
  - `sandbox-hub run spec.yaml`: starts a sandbox from a saved spec through
    the same API, for debugging without a CI system. It needs `agent.env`
    supplied by the operator, or a `--shell` entrypoint override, which is
    allowed only for profiles that permit it.
- **Versioning.** `apiVersion` is the contract. Adding optional fields is
  backward compatible. Renaming fields, changing what a field means, or
  making a field required needs `sandbox/v2`. During a migration window the
  hub accepts both versions.

### 10. Per-job overrides

#### 10.1 Bounds belong to the admin (profile config)

Where a job's sandbox settings come from, in order (later wins, always inside
the bounds):

1. hub profile defaults
2. adapter pool settings
3. per-job overrides, from trusted sources only (§10.3)

The profile says what may be overridden, and how far:

```yaml
profiles:
  default:
    runtime: sysbox-runc
    resources: { cpus: 2, memoryMB: 4096 }
    overridable:
      resources.cpus:      { max: 8 }
      resources.memoryMB:  { max: 16384 }
      lifetime.max:        { max: 4h }
      volumes:             { kinds: [workflow, repo] }
      metrics.labels:      { keys: [team] }
      when: { protectedRef: true }   # optional: overrides only on protected refs
```

- If a field is not listed, it can't be overridden. `runtime` and anything
  that weakens isolation (network allow-lists, privileged features) can't be
  listed unless `runner.allowedRuntimes` already permits that runtime for the
  profile.
- A value outside the bounds is rejected (`422`, listing every violation). It
  is never clamped, so a mistake shows up in the job log instead of producing
  a smaller sandbox nobody asked for.
- The adapter reports a `422` to the CI system as a failed job with the
  violation text, where the driver can do that (GitHub: the job fails at
  setup). It never retries the request.

#### 10.2 Trust: who may set what

On pull requests, the CI-side configuration (workflow files, labels,
variables) is written by whoever opened the PR, possibly from a fork.

- `job.*` fields (owner, repository, event, ref, protectedRef, fork) are set
  only by the adapter's driver, from the CI system's API. They are never
  taken from job-supplied configuration. The hub treats them as facts for
  `when:` conditions, volume keys and registry-cache authorization.
- Override **values** may come from job-supplied configuration, but they are
  checked against the bounds, and the `when:` conditions use the trusted
  `job.*` facts.
- `agent.env` is opaque to the hub and is never used for decisions.

#### 10.3 Override sources per driver

The adapter translates what each CI system already offers. Users don't need
to learn a new file format.

| Driver | Start-time fields | Live fields | Source |
|---|---|---|---|
| GitHub | **per pool only**, see below | per job | `runs-on` labels pick the pool; live overrides from an allow-listed set of job metadata the scaleset API returns at job start (to verify: which fields are available; the actions-runner env is not visible to the adapter) |
| GitLab (custom executor) | per job — job variables are known in `prepare` | per job | CI variables (e.g. `SANDBOX_CPUS`); needs `exec` mode (§6 RFC) |
| Jenkins (GHA-002) | per node label | per job | node labels; build parameters for live fields |
| custom intake | per job | per job | the `SandboxJob` is the native format |

**The GitHub limitation.** With scale sets, the registration (JIT config,
`internal/driver/github/github.go` `Register` → `GenerateJitRunnerConfig`) is
for a *runner*, not a job. GitHub gives any matching job to whichever idle
runner of that scale set comes first, so the sandbox is created before the
job is known. That means start-time fields can't vary per job on GitHub. A
job gets different resources or another runtime by choosing another pool
(`runs-on`), which is what profiles do today. Verify this against the
`actions/scaleset` API before Phase E; if a per-job registration exists, this
row changes.

A repository file (`.sandbox.yaml`) as an extra source is **not** in this
RFC. If it is added later, on pull requests it must be read from the default
branch, not from the PR's commit (§10.2).

#### 10.4 Metrics and audit

- `sandbox_overrides_total{profile, field, result="applied|rejected"}`.
- The resolved spec (without `agent.env`) is attached to the per-run metrics
  and logged once per sandbox, so "why did this job get 8 CPUs" can be
  answered afterwards.

## Acceptance criteria

- [x] Owner confirmed the tool names (`sandbox-hub`, `sandbox-adapter-ci`),
      the `SBX` prefix with the `tool:` field, hub-owned profiles and images,
      agent-as-mount, and the no-reimplemented-engines decision
      (2026-11-13, recorded in Context). The per-key table in §4 is
      confirmed in principle; the migration goldens re-check it.
- [ ] Phase A merged with no behaviour change. Proven by the existing goldens
      (Docker create requests, every example's runner template and admission
      inputs, `-h`, `-print-schema`, `-print-config`).
- [ ] API v1 documented as a versioned interface, including:
      - the `mode` field reserved (§6)
      - per-client profile access and the `owner` binding
      - admission refusal as `429` with a reason

      Contract tests run the same suite against both the in-process
      implementation and the HTTP client.
- [ ] The adapter process runs without root and without access to the Docker
      socket, and the hub process never reads CI credentials. Verified by
      the systemd units and a test.
- [ ] Two tools under `tools/`, each with VERSION, `make gate`, release
      workflow, images and deploy tarball. The first releases are published.
- [ ] Config migration golden-tested over every file in `examples/`.
      Container adoption across the cutover is tested with the fake runtime
      and verified live on bbb-invoices.
- [ ] `SandboxJob` v1 (§9): JSON Schema published in the release, Go types
      in `api/`, `x-sandbox-apply` on every field, `validate` and `run`
      subcommands. Golden tests: every `examples/` profile → the spec the
      adapter sends → the resolved spec equals today's runner template.
- [ ] Start fields sent to a running sandbox are rejected (`422`), with a
      test per field kind.
- [ ] Overrides (§10), Phase E:
      - [ ] `overridable` bounds, including `when:` conditions on trusted
            `job.*` facts. Out-of-bounds values are rejected with every
            violation listed, never clamped.
      - [ ] `runtime` and isolation-weakening fields can't be made
            overridable beyond `allowedRuntimes`. Config load rejects this,
            with a test.
      - [ ] Tests for the trust rules: job-supplied config can't set
            `job.*`; a fork PR can't trigger `when: {protectedRef: true}`
            overrides.
      - [ ] GitHub source implemented after the scaleset API check in
            §10.3, with the result recorded in this RFC. Exec-mode sources
            (GitLab, custom intake) are left to the §6 exec RFC.
      - [ ] Override metrics and the resolved-spec audit log line (§10.4).
- [ ] README, PROJECT.md (each tool), rfc/README.md (`SBX` prefix, `tool:`
      field) and PROGRESS.md updated. Open GHA tickets annotated with their
      successor tool.

## Validation

- Unit and contract tests (fakes in each tool's `testutil`).
- Kill tests:
  - kill the hub with jobs running: the adapter stops accepting, then
    resumes
  - kill the adapter: sandboxes keep running, and the adapter adopts them on
    restart
- Live on bbb-invoices:
  - the GHA-021 login probe and the container-jobs probe pass through the new
    pair
  - `/metrics` from both tools covers today's dashboards (list the renamed
    series)
  - Phase E: one override inside the bounds is applied, and one outside them
    fails the job with the violation text in the GitHub job log
- `sandbox-hub run` replays a resolved spec saved from a live job, on a
  scratch profile

## Completion
- Commit/PR:
- Date:
- Notes:
