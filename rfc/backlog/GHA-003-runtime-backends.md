---
id: GHA-003
title: Runtime backends (OCI runtimes under Docker, other engines, macOS VMs) with capability checks
state: TODO
owner: ""
priority: low
depends: [GHA-022]
created: 2026-10-30
found-in: design discussion after the 0.2.0 rollout — "should we support container runtimes besides Docker?"
---

# GHA-003 — Runtime backends

## Context

`tools/gha-scaleset` runs every runner as a Docker container under
`sysbox-runc`. Two layers are involved and are often conflated:

| Layer | What it is | Today |
|---|---|---|
| **Engine** | API the daemon talks to: creates/lists/removes containers, networks, images | Docker Engine only (`internal/runtime/docker.go`, Docker Go SDK; `DOCKER_HOST` honoured) |
| **OCI runtime** | What actually executes the container under the engine | `runner.runtime` (global, root only), default `sysbox-runc`; any name registered in Docker is accepted, but only Sysbox is tested |

The scaler only depends on the `runtime.Runtime` interface
(`internal/runtime/docker.go:98`: `Start`, `Remove`, `List`, `CountManaged`,
`Pid`, `Wait`), so a new engine is "another implementation" — the same seam
GHA-002 uses for CI drivers.

What silently assumes Sysbox + a Linux host today:

- **Docker-in-Docker without `--privileged`.** The runner image starts its own
  `dockerd`; Sysbox makes that work unprivileged. Under plain `runc` it fails
  (or needs `--privileged`, which is root on the host).
- **Per-job volumes** (`volumes.repo`, `volumes.workflow`):
  `HostMounter.AttachIDMapped` (`internal/runtime/repovol_linux.go`) opens
  `/proc/<pid>/ns/user` of the container's init (from `Runtime.Pid`) and
  attaches an ID-mapped mount with `open_tree` + `mount_setattr` + `move_mount`.
  This needs the container to live in the **host kernel** with a **user
  namespace** whose mapping matches what Sysbox sets up. A VM-based runtime has
  no such pid/userns on the host.
- **Staged mounts** (noexec/nosuid/nodev under `/run/gha-scaleset/stage`):
  host-kernel mounts, bind-mounted at create time.
- **Ownership** of managed volume dirs (uid 1001 on the host == uid 1001 in the
  runner) relies on Sysbox ID-mapping.
- Preflight error text says "install sysbox" for any missing runtime.

Platform checks already exist for one axis — the daemon's OS
(`internal/config/platform.go`, `Capabilities{JobVolumes, StagedMounts}`;
macOS rejects per-job volumes and noexec at load time). There is no equivalent
for the runtime axis: a non-Sysbox runtime that can't do something fails only
when a job starts.

> **Update 2026-11-11:** the interface parts of this RFC (capability model,
> registry, runtime-neutral spec, optional abilities such as live volume
> attach and stats) moved to **GHA-022**, which ships them with `sysbox-runc`
> as the only backend. `runner.runtime` keeps its name; values are the
> registered backends, and root `runner.allowedRuntimes` (GHA-017) replaces
> the `runner.runtimeUnsafe` idea below. This RFC remains the place for the
> VM backends (`kata`, `microvm`, `kvm`) and the other-engine decisions.

> **Update 2026-11-12 (GHA-022 done):** GHA-022 shipped `PidSource` (host
> pid; cgroup + netns metrics) instead of `StatsSource`. VM backends add
> `StatsSource` (guest agent) here and switch resource metrics to it.

## Goal

1. Every (engine, runtime, OS) combination the tool accepts either works for
   all configured features or is **rejected at config load / preflight** with
   an explicit error — never at job time.
2. A documented, tested path to stronger isolation than Sysbox (VM-per-runner)
   without changing scaler, profiles, drivers or metrics.
3. A clear decision record for engines other than Docker, so the question is
   not re-opened without new facts.

## Scope

In:
- Runtime capability model + checks (generalising `platform.go`).
- First non-Sysbox runtime under Docker: **Kata Containers** (evaluation, then
  support if it passes).
- Design + go/no-go criteria for **Podman** and **containerd (nerdctl)** engines.
- macOS VM runners: problem statement only (see §5); implementation is a
  separate ticket if pursued.

Out:
- Kubernetes (the tool is deliberately Docker-only).
- Running the daemon itself in a container (decided against on 2026-10-30: it
  needs the Docker socket, host netns for the firewall and host mount
  privileges, so a container adds no isolation and would itself need to be
  privileged, i.e. not Sysbox).
- New CI drivers (GHA-002).

## Design notes

Vendor facts below are as known at writing time and **must be verified
against current docs/releases** before implementing; they decide the go/no-go.

### 1. Capability model

Replace the OS-only `Capabilities` with one computed from OS **and** runtime:

```go
type Capabilities struct {
    OS, Engine, Runtime string
    NestedDocker  bool // dockerd inside the runner without --privileged
    JobVolumes    bool // attach into a running container (repo/workflow)
    StagedMounts  bool // noexec / nosuid,nodev host staging
    IDMappedOwner bool // host uid 1001 == runner uid 1001 on managed dirs
    HostKernel    bool // container shares the host kernel (Pid/userns valid)
}
```

- A static table per known runtime, intersected with the OS capabilities.
  Unknown runtime names: allowed only with `runner.runtimeUnsafe: true`
  (name TBD) and treated as all-false except what preflight can prove.
- `config` rejects configured features the profile's runtime lacks (same
  message style as macOS today). `runner.runtime` stays global, so this is a
  root-level check that applies to every profile.
- Preflight additionally probes what can be probed (runtime registered,
  `docker info` security options, a throwaway container that starts `dockerd`
  if `NestedDocker` is claimed) — optional `-check --deep`.
- `-h` "Platform" section becomes "Platform and runtime" with the table.
- `Runtime.Pid` contract documented: only meaningful when `HostKernel`.

Expected table (to verify):

| Runtime (under Docker) | Isolation | NestedDocker | JobVolumes | StagedMounts | IDMappedOwner |
|---|---|---|---|---|---|
| `sysbox-runc` | userns + syscall interception, host kernel | yes | yes | yes | yes |
| `kata-runtime` / `io.containerd.kata.v2` | lightweight VM per container, own kernel | likely, inside the VM (privileged within the guest only) — verify | **no** (no host pid/userns to attach into; would need a guest agent / virtiofs hot-add) | create-time only (via virtiofs share) — verify noexec propagation | verify (virtiofs uid handling) |
| `runsc` (gVisor) | user-space kernel | limited/experimental — verify | no | verify | verify |
| `runc` | namespaces only | **no** without `--privileged` → refuse | yes | yes | no (no userns by default) |

`runc` is listed only to be rejected with a clear message (DinD would need
`--privileged` = root on the host).

### 2. Kata under Docker (first candidate)

Why: a VM boundary per job is stronger than Sysbox against kernel exploits,
and it plugs in as just another `runner.runtime` value.

To evaluate on a scratch host (not bbb-invoices prod):
- Install Kata, register it in Docker; nested virt (KVM) availability on the
  target hardware/VPS — a hard requirement.
- Runner image boots, private `dockerd` starts, a job that builds and runs a
  container passes; measure start latency and memory overhead vs Sysbox.
- Shared/extra volumes at create time: permissions, `ro`, `noexec`.
- Per-job volumes: expected unsupported → config rejects them for Kata
  profiles. Possible later design: attach at create time from a pre-claimed
  slot, or a guest-side agent (separate ticket).
- `CountManaged`, `Wait`, `Remove`, owner labels, `-print-config`, metrics
  unchanged.

Go if: jobs with nested Docker pass and overhead is acceptable for the
`maxRunners` budget. Otherwise document as unsupported and close this part.

### 3. Other engines: Podman, containerd/nerdctl

- **Podman's Docker-compatible socket** (`DOCKER_HOST=unix:///run/podman/podman.sock`)
  may appear to work with the existing Docker implementation, but runtime
  registration, networks/firewall (netavark vs Docker bridges + our iptables in
  `deploy/setup-network.sh`), mount semantics and Sysbox support differ.
  Until supported, preflight should **detect a non-Docker engine**
  (`docker info` / `/version` component names) and refuse with an explicit
  message instead of half-working.
- A real backend means a second `runtime.Runtime` implementation (native API),
  network setup per engine, and Sysbox (or another isolating runtime) working
  under that engine.
- Go/no-go: Sysbox officially supports the engine **and** there is a concrete
  host that can't run Docker. Neither is true today; record the decision.

### 4. Configuration (backwards compatible)

- Keep `runner.runtime` (global). Add nothing else for Kata beyond what the
  capability checks need.
- If a second engine ships: `runner.engine: docker | podman | containerd`
  (global, default `docker`), engine endpoint stays env-driven (`DOCKER_HOST`
  etc.) or `runner.engineHost`.
- Each new key goes through the option table so flags/env/schema/help/
  `99-advanced.yaml` tests cover it automatically.

### 5. macOS VM runners (problem statement only)

Today macOS hosts run Linux containers in a Linux VM. Running **macOS** jobs
(Xcode etc.) would need a VM-per-job backend (e.g. Tart/Virtualization.framework)
behind `runtime.Runtime`, a different runner image format (VM images, not OCI
containers), and its own capability row (no Docker-in-runner, no Sysbox).
That is large enough to be its own RFC; this ticket only reserves the
capability model for it.

### 6. Metrics and logs

- Add `runtime` (and later `engine`) label to `gha_scaleset_build_info` or a
  new `gha_scaleset_runtime_info` gauge — low cardinality, global.
- Preflight log line already prints `runtime=`; add `engine=`.

## Acceptance criteria

- [ ] Capability model covers OS × runtime; `platform.go` generalised; unknown
      runtimes need an explicit opt-in.
- [ ] Config/preflight reject per-job volumes, noexec staging and nested Docker
      on runtimes that can't provide them, with tests per table row.
- [ ] `runc` (no isolation) refused with a clear message unless explicitly
      opted in.
- [ ] Preflight detects a non-Docker engine behind `DOCKER_HOST` (e.g. Podman)
      and refuses it while unsupported.
- [ ] Kata evaluated on a scratch host; result recorded here; if go: README
      "Runtimes" section, example, live smoke run; if no-go: documented.
- [ ] Podman/containerd go/no-go recorded with the facts that decided it.
- [ ] `-h` and README show the platform × runtime table.
- [ ] VERSION bumped (minor) if behaviour or options change.

## Validation

- Unit tests: capability table, config rejection messages per runtime and OS,
  engine detection against a fake `/version`/`info` response.
- Existing scaler/runtime tests unchanged and green.
- Kata: live run on a scratch host with nested Docker job + shared/extra
  volumes; mixed profiles sharing the server-wide `maxRunners`.
- bbb-invoices (Sysbox) untouched: `-check` passes with the new build before
  any rollout.

## Completion
- Commit/PR:
- Date:
- Notes:
