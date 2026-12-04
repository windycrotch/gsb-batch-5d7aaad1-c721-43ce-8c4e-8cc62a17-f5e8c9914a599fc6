---
id: GHA-022
title: Runtime backend interface - registry, capabilities, runtime-neutral runner spec (no behaviour change)
state: DONE
owner: "dit-darius"
priority: high
depends: []
created: 2026-11-11
found-in: GHA-017 design (runc, host) and GHA-003 (kata, microvm, kvm) need runtimes that don't share the host kernel or aren't Docker
---

# GHA-022 — Runtime backend interface

## Context

`internal/runtime` has one implementation, `*runtime.Docker`, behind
`runtime.Runtime` (= `Lifecycle` + `Inventory` + `Inspector`, split in
GHA-016). The scaler only uses `Start`, `Remove`, `Wait`, `List`,
`ReadFile` and `Pid`. That shape is mostly right, but it silently assumes
every runner is a Docker container in the host kernel:

| Assumption | Relied on by | Breaks for |
|---|---|---|
| `Pid()` = host pid of the runner's init | per-job volumes (`/proc/<pid>/ns/user` + ID-mapped mount, `internal/scaler/jobs.go`, `repovol_linux.go`), resource metrics (netns counters, `cmd/gha-scaleset/resmetrics.go`) | VMs (kata, microvm, kvm): no host pid inside the guest |
| Runner cgroup at `system.slice/docker-<id>.scope` (or a runner slice) | resource metrics, floors | VMs: the cgroup holds the hypervisor, not the job |
| `Spec` = Docker settings (`Runtime`, `CgroupParent`, blkio device throttles, bind mounts, rslave job slots) | `runtime.Docker` | `host` (GHA-017: overlay + namespaces), microvm/kvm (rootfs/disk image, kernel, tap device, virtiofs) |
| Runner identified by a Docker container id | adoption, removal, metrics, DNS | `host` (process tree), VMs (VMM instance) |
| `ReadFile` via the Docker API | prep phases (`/run/gha-phases`) | non-Docker backends |
| `runner.runtime` is passed to Docker as the OCI runtime name; any registered name accepted | `hostConfig` | `host`, microvm, kvm have no Docker runtime |

Capability checks exist only per OS (`internal/config/platform.go`:
`JobVolumes`, `StagedMounts`). A runtime that can't do something fails at
job time, not at config load.

Precedent in the code: the DNS forwarder already asks the runtime for an
optional ability by interface (`cmd/gha-scaleset/dnssetup.go`:
`addressable{ContainerIP}`). This RFC makes that the rule.

Consumers waiting on this: GHA-017 (`runc`, `host`, sandbox), GHA-003
(`kata`, `microvm`, `kvm`).

## Goal

1. A runtime is a **backend**: one package, registered by name, selected by
   `runner.runtime`. Adding one (kata, microvm, kvm, ...) = a new package +
   registration, with **no edits** in the scaler, config or metrics
   (DEVELOPMENT.md §2.3, the same seam as `ci.Register` for CI drivers).
2. Every backend **declares what it can do**; config load rejects features a
   backend lacks, with the key to change. Never fail at job time.
3. Optional abilities (live volume attach, file read, stats, address) are
   separate small interfaces, so a backend that can't provide one simply
   doesn't implement it (Liskov: any backend substitutes for another within
   what it declares).
4. **No behaviour change** in this RFC: today's Docker code becomes the
   `sysbox-runc` backend; configs, metrics, schema, `-print-config` and the
   runner containers stay byte-identical. GHA-017 and GHA-003 build on it.

## Design

### 1. Configuration: `runner.runtime` keeps its name and meaning

`runner.runtime` stays "the runtime runners run under", default
`sysbox-runc`. What changes is internal: the value names a registered
backend instead of being passed to Docker verbatim.

- Accepted values: the registered backends (closed list, generated into the
  schema enum, `-h` and the README). In this RFC only `sysbox-runc` is
  registered, so existing configs keep working unchanged.
- An unknown name is a config error listing the valid ones. (Today any name
  registered in Docker is accepted; only `sysbox-runc` is used or tested.)
- Each backend owns its Docker OCI runtime name internally where it has one
  (`sysbox-runc` → `sysbox-runc`; later `runc` → `runc` + privileged,
  `kata` → `io.containerd.kata.v2`). A custom Docker runtime, if ever needed,
  is a new backend entry, not a free-text field.
- Scope stays root-only here. GHA-017 makes it per profile with
  `runner.allowedRuntimes`.

### 2. Interfaces (`internal/runtime`)

```go
// Backend is one runtime implementation, registered by name.
type Backend interface {
	Name() string                 // the runner.runtime value
	Capabilities() Capabilities   // static: what this backend can ever do
	Preflight(ctx context.Context, p PreflightSpec) error // installed/registered, image usable, KVM present, ...
	Lifecycle
	Inventory
}

type Lifecycle interface {
	Start(ctx context.Context, s RunnerSpec) (Handle, error)
	Wait(ctx context.Context, h Handle) error
	// Remove must refuse runners not owned by owner (unchanged contract).
	Remove(ctx context.Context, h Handle, owner string) error
}

type Inventory interface {
	List(ctx context.Context, owner string) ([]Runner, error) // survives daemon restarts (adoption)
	CountManaged(ctx context.Context) (int, error)            // this backend, all profiles
}

// Handle identifies a runner across backends and restarts.
type Handle struct {
	Backend string // backend name
	ID      string // backend-specific: container id, process-tree key, VM id
}

// Optional abilities. A backend implements one only if its Capabilities say
// so; callers type-assert and fall back (feature off / metric absent).
type VolumeAttacher interface { // per-job volumes after start (replaces Pid + ID-mapped mount in the scaler)
	AttachVolume(ctx context.Context, h Handle, v LiveMount) error
	DetachVolume(ctx context.Context, h Handle, target string) error
}
type FileReader interface { // small files from inside the runner (prep phases)
	ReadFile(ctx context.Context, h Handle, path string) ([]byte, error)
}
type StatsSource interface { // replaces cgroup-dir + pid lookups in metrics
	Stats(ctx context.Context, h Handle) (resources.Sample, error)
	NestedStats(ctx context.Context, h Handle) ([]resources.NestedSample, error)
}
type Addresser interface { // DNS forwarder, firewall (was dnssetup.addressable)
	Addr(ctx context.Context, h Handle, network string) (netip.Addr, error)
}
```

`Pid` leaves the public interface. The Docker backends keep it internally
to implement `VolumeAttacher` and `StatsSource` exactly as today.

### 3. `RunnerSpec`: what a runner needs, not how a runtime provides it

```go
type RunnerSpec struct {
	SpecIdentity                // Name, Owner, Profile, ScaleSet (unchanged)
	Image     string
	Network   string
	Resources Resources         // CPUs, MemoryMB, Pids, floors (shares, memory low), IO (bandwidth, IOPS, weight), DiskMB
	Volumes   []StartMount      // at start: host path, target, read-only, noexec/nosuid/nodev (already staged on the host)
	JobSlots  []JobSlot         // live mounts filled on JobStarted (needs VolumeAttacher or start-time slots)
	Env       map[string]string // driver registration + runner env (registry cache, mirror, DNS, volume env)
	DNS       []string
	Entrypoint []string         // diagnostics only
	Placement Placement         // backend-neutral: cgroup slice name, disk image dirs; each backend maps what it can
}
```

Each backend translates it: the Docker backends into `container.Config` +
`HostConfig` (exactly today's `containerConfig`/`hostConfig`, moved), `host`
into overlay + namespaces + scope (GHA-017), VM backends into rootfs/disk,
vCPUs, memory, tap, virtiofs (GHA-003). Docker-only details
(`CgroupParent`, `/dev/block/<maj:min>`, bind propagation) move out of the
shared type into the Docker backend.

### 4. Capabilities and config validation

```go
type Capabilities struct {
	Isolation        Isolation // Container, ContainerUserns, Process, VM
	HostKernel       bool      // job processes in the host kernel
	NestedDocker     bool      // dockerd inside the runner
	NestedNamespaces bool      // bwrap-style user/mount/pid namespaces inside the job
	LiveVolumes      bool      // VolumeAttacher (per-job repo/workflow volumes)
	StartVolumes     bool      // shared/extra volumes
	NoexecVolumes    bool      // noexec/nosuid/nodev honoured on volumes
	DiskCap          bool      // runner.resources.max.diskMB
	Floors           bool      // GHA-011 cpu.weight / memory.low semantics
	IOLimits         bool      // bandwidth/IOPS limits
	Stats            bool      // StatsSource (per-runner metrics)
}
```

- `internal/config/platform.go` generalises to **OS × backend**: the
  effective capabilities are the backend's row intersected with the OS's.
  Config load rejects, per profile, every configured feature the effective
  row lacks, naming the key (same style as today's macOS messages):
  `aux.x.volumes.repo: per-job volumes are not supported by runtime microvm`.
- `-h` "Platform" becomes "Platform and runtimes", generated from the
  registered backends, so it can't go stale.
- Config sees backends through a small read-only registry
  (`runtime.Names()`, `runtime.CapabilitiesOf(name)`), so `internal/config`
  does not import Docker.

### 5. Registry and wiring

- `runtime.Register(Backend)` at init, like `ci.Register`; `runtime.Get(name)`.
  Each backend lives in its own package (`internal/runtime/docker` for
  `sysbox-runc` now; GHA-017 adds `runc` to it and `internal/runtime/host`;
  GHA-003 adds `kata`, `microvm`, `kvm`).
- The daemon resolves one backend per profile (all `sysbox-runc` until
  GHA-017), passes it to the scaler, and asks for optional abilities by
  interface (metrics: `StatsSource`, DNS: `Addresser`, prep: `FileReader`,
  per-job volumes: `VolumeAttacher`).
- Adoption after a restart: every registered backend lists its runners for
  the owner; the scaler stores `Handle`s.
- Test fakes (`internal/testutil`) implement `Backend` and each optional
  interface separately, so tests cover "ability missing" paths.

### 6. Expected capability rows (filled by the RFCs that add them)

| | sysbox-runc | runc | host | kata | microvm | kvm |
|---|---|---|---|---|---|---|
| RFC | **this** | GHA-017 | GHA-017 | GHA-003 | GHA-003 | GHA-003 |
| Isolation | ContainerUserns | Container (privileged) | Process + sandbox | VM | VM | VM |
| HostKernel | yes | yes | yes | no | no | no |
| NestedDocker | yes | yes | yes | yes | yes | yes |
| NestedNamespaces | no (Sysbox bug, GHA-017) | yes | yes | yes | yes | yes |
| LiveVolumes | yes | no (no userns) | expected yes | later (guest agent) | later | later |
| StartVolumes / Noexec | yes / yes | yes / yes | yes / yes | virtiofs / verify | limited / verify | virtiofs / verify |
| DiskCap, Floors, IOLimits | yes | yes | yes | verify | verify | verify |
| Stats | cgroup | cgroup | cgroup | guest agent | guest agent | guest agent |

Only the `sysbox-runc` row is in scope here; the others are the contract
the later RFCs fill.

## Acceptance criteria

- [x] `Backend`, `Lifecycle`, `Inventory`, `Handle`, `RunnerSpec`,
      `Capabilities` and the optional interfaces (`VolumeAttacher`,
      `FileReader`, `StatsSource`, `Addresser`) in `internal/runtime`, each
      within the size caps.
- [x] Today's Docker code is the `sysbox-runc` backend in its own package,
      registered via `runtime.Register`; `Pid` used only inside it.
- [x] Scaler, metrics, DNS and per-job volumes use the backend and optional
      interfaces only; no type switches on concrete backends, no Docker
      imports outside the backend package (enforced by a test listing
      imports).
- [x] `runner.runtime` validated against the registered backends (enum in
      schema/help/README generated); unknown name = config error listing
      valid ones.
- [x] OS × backend capability check replaces `platform.go`'s OS-only one;
      tests per capability with a fake backend lacking it (rejected at
      load, key named).
- [x] No behaviour change, verified by before/after comparison: `-h`,
      `-print-schema` (apart from the new enum), `-print-config` for every
      example, the Docker Engine API requests of `Start` (create body,
      mounts order, labels), `/metrics` exposition, and a live run on
      bbb-invoices (prod config `-check`, one job end to end on a scratch
      scale set).
- [x] GHA-017 and GHA-003 updated to build on this (depends, capability
      rows, `runner.runtime` semantics).
- [x] Gates: `make gate` (size caps, coverage floors) green.

## Validation

- Unit: registry, capability intersection, config rejection messages,
  scaler against a fake backend with and without each optional interface.
- Golden: the Docker create request for each example config, before and
  after (the GHA-016 fake Engine API records it).
- Live: scratch scale set on bbb-invoices running a job that uses per-job
  volumes, the registry cache and the DNS forwarder; prod untouched.

## Open points

- `Handle` persistence: the job store (`jobs-<owner>.json`) keys by runner
  name today; add the backend name so mixed backends on one host adopt
  correctly after GHA-017.
- `StatsSource` for VMs needs a guest agent protocol (GHA-003); this RFC
  only defines the interface.
- Whether `Preflight` should also probe capabilities it can verify
  (e.g. start a throwaway runner for `NestedNamespaces`) behind `-check
  --deep` (GHA-003 proposed it).

## Implementation status (2026-11-12)

Commits: 68523a5 (golden guards), 3faa687 (Backend + registry, Docker code
in `internal/runtime/docker`, `internal/hostnet`), dfd6bb3, b57af2b (config
validation, generated enum/help/README table, import guard, tests).

Done and verified:
- `runtime.Backend` (Name, Capabilities, Preflight, Lifecycle, Inventory),
  `Capabilities`, `Isolation`, registry (`Register`, `Get`, `Names`,
  `CapabilitiesOf`); `sysbox-runc` registered from `internal/runtime/docker`;
  Docker client opened lazily.
- Optional abilities by interface, callers type-assert with fallbacks:
  `VolumeAttacher`, `FileReader`, `PidSource`, `Addresser`. Test fakes:
  `testutil.Fake` (all) and `testutil.Minimal` (none).
- Config: unknown `runner.runtime` rejected listing valid names; per-profile
  backend capability check after the OS check (`internal/config/runtimecaps.go`),
  key named, e.g. `aux.x.volumes.repo: per-job volumes are not supported by
  runtime <name>`. Config imports only the registry.
- Enum in schema/`-h` and the README runtime table generated from the
  registry (README test fails when stale); `-h` gets a "Runtimes" section.
- Docker SDK imported only by `internal/runtime/docker` (test).
- Before/after: `-print-config` identical for every example; `-h` and schema
  differ only by the enum and the Runtimes section; Docker create request
  golden unchanged; prod config `-check` output identical (old vs new binary);
  `/metrics` series shapes identical (101, idle scratch daemon); live run on a
  scratch scale set (`docs/spikes/runtime-backend-2026-11/`): 7 jobs
  succeeded, repo/workflow volumes attached 8/8, prep phases read 8/8,
  runner resource series present, no ERROR. The single probe FAIL
  (`nested:docker-run:volume`, `alpine:3.20` pull race) is pre-existing:
  identical in the 2026-11-09 container-jobs baseline.

Resolved deviations (2026-11-12, b3c4894):
1. `runtime.Handle{Backend, ID}` is implemented: Lifecycle, Inventory
   (`Container` embeds it) and the optional abilities take handles; the
   scaler stores them. The job store records the backend per entry and
   adoption ignores a job stored by another backend (entries without one
   predate this RFC = `sysbox-runc`).
2. `RunnerSpec` is implemented: no `Runtime` field (each backend owns its
   OCI runtime; `Docker.Start(ctx, ociRuntime, spec)`), `CgroupParent` ->
   `Slice`. `IODev` (host block device of the runner's data) and the disk
   dirs stay: host-kernel backends all use them; VM backends map or reject
   them via `Capabilities` (IOLimits, DiskCap).

Accepted as amendments to the design:
3. `PidSource` instead of `StatsSource` for now: every backend in GHA-017
   is in the host kernel, so cgroup + pid metrics work unchanged.
   `StatsSource` moves to GHA-003 (VMs), which needs a guest agent anyway.
4. `VolumeAttacher.Attacher(ctx, h) -> attach(v, runner, key)` resolves the
   runner's namespace once and attaches several volumes; no detach (slots
   are released with the runner). Shape kept.
5. The backend check sits beside the OS check (`platform.go` messages
   unchanged); the effective capability is still OS x backend.

## Completion
- Commit/PR: 68523a5 (golden guards), 3faa687 (Backend + registry, Docker
  backend package, hostnet), dfd6bb3, b57af2b (config validation,
  generated enum/help/README, import guard), 9c89ab0 (live verification),
  b3c4894 (Handle, RunnerSpec, job store backend).
- Date: 2026-11-12
- Notes: no behaviour change verified (golden create request, -print-config,
  prod -check, /metrics series, scratch scale set run on bbb-invoices).
  StatsSource deferred to GHA-003 (amendment 3).
