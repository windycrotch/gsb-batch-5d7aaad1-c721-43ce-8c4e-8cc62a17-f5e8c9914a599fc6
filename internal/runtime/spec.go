// Runtime-neutral runner description and ownership labels (rfc GHA-022).
package runtime

import (
	"context"
	"errors"
	"time"
)

// OwnerKey builds the ownership key for a profile's scale set.
func OwnerKey(profile, scaleSet string) string { return profile + "/" + scaleSet }

// RunnerSpec describes what one runner needs, not how a runtime provides
// it (rfc GHA-022): each backend translates it (Docker: container + host
// config; host: overlay + namespaces + scope; VMs: rootfs, vCPUs, virtiofs).
// Which runtime runs it is the backend's choice, never a spec field. Fields
// are grouped into embedded sub-structs (SpecIdentity, ResourceLimits,
// IOLimits); the promoted names (spec.Name, spec.CPUs) work as if declared
// here.
type RunnerSpec struct {
	SpecIdentity
	Image   string
	Network string
	ResourceLimits
	IOLimits
	// Disk: host dirs on a capped disk image for the runner's own
	// docker data and work dir ("" = not capped).
	DiskDocker, DiskWork string
	// Mounts: volumes mounted at start (shared + extra volumes).
	Mounts []VolumeMount
	// JobSlots: per-runner slots of per-job volumes (repo, workflow); the
	// backend makes the directory attached on JobStarted visible inside.
	JobSlots       []JobSlot
	RegistryMirror string
	// RegistryCache: registry cache client config for this runner (empty URL = none).
	RegistryCache CacheSpec
	// Env: CI-driver registration env (e.g. ACTIONS_RUNNER_INPUT_JITCONFIG).
	Env map[string]string
	// Entrypoint overrides the image entrypoint (diagnostics only; empty = image default).
	Entrypoint []string
	// DNS: servers the runner (and, via RUNBOX_DNS, its own dockerd's
	// containers) resolve through, in order; empty = Docker's default (rfc GHA-018).
	DNS         []string
	RunnerState // rfc GHA-026: sandbox and sticky (promoted: s.Sandbox, s.Sticky)
}

// RunnerState groups the rfc GHA-026 runner settings.
type RunnerState struct {
	// Sandbox: the runner's filesystem settings (runner.sandbox).
	Sandbox SandboxSpec
	// Sticky (runner.sticky): "" = ephemeral; else the key whose kept state
	// (root filesystem, Docker data, work dir) this runner starts from and
	// leaves behind for the next one.
	Sticky string
}

// SandboxSpec: what every runtime honours or rejects (Capabilities).
type SandboxSpec struct {
	// TmpMB > 0: /tmp is a tmpfs of this size (0 = the runtime's default:
	// containers keep /tmp on their root, host uses an unbounded tmpfs).
	TmpMB int64
	// TmpNoexec: /tmp is mounted noexec (with TmpMB > 0 or on host).
	TmpNoexec bool
	// ShmMB > 0: size of /dev/shm (0 = the runtime's default: Docker 64 MiB,
	// host unbounded).
	ShmMB int64
	// ReadOnly: paths inside the runner made read-only (bind remount);
	// absolute, existing in the image.
	ReadOnly []string
}

// SpecIdentity names a runner container and its owning profile / scale set.
type SpecIdentity struct {
	Name     string
	Owner    string // OwnerKey(profile, scale set)
	Profile  string
	ScaleSet string
}

// ResourceLimits are the CPU / memory / pids caps and floors of a runner.
type ResourceLimits struct {
	CPUs      float64
	MemoryMB  int64
	PidsLimit int64
	// Slice: systemd slice the runner runs in (rfc GHA-009 limits), e.g.
	// runbox-runners-default.slice. "" = the backend's default.
	Slice string
	// Floors (rfc GHA-011): CPUShares -> cpu.weight (1024 per guaranteed
	// CPU, 0 = Docker default), MemoryLowMB -> memory.low (0 = none).
	CPUShares   int64
	MemoryLowMB int64
}

// IOLimits are block IO limits on the host block device IODev
// ("major:minor") that holds the runner's data; 0 = unlimited/default.
type IOLimits struct {
	IODev                   string
	IOReadBps, IOWriteBps   uint64
	IOReadIOPS, IOWriteIOPS uint64
	IOWeight                uint16
}

// CacheSpec is what a runner needs to use the registry cache.
type CacheSpec struct {
	URL        string   // http://<gateway ip>:<port>
	Token      string   // this runner's token
	Registries []string // registries routed through the registry cache
}

// VolumeMount is a bind mount applied at container start. Source may be a
// staging mount prepared by Stager (to apply noexec), or the host path itself.
type VolumeMount struct {
	Source   string
	Target   string
	ReadOnly bool
	Env      string // optional env var exported with Target (e.g. RUNNER_SHARED_DIR)
}

// JobSlot is one per-job volume's slot for a runner.
type JobSlot struct {
	Kind  string // "repo" | "workflow" -> env RUNNER_<KIND>_DIR
	Slot  string // host slot directory
	Mount string // mount point inside the runner
}

// Handle identifies one runner across backends and daemon restarts
// (rfc GHA-022): the backend that runs it and that backend's own id
// (container id, process-tree key, VM id).
type Handle struct {
	Backend string
	ID      string
}

// String is the backend id (logs, metrics: Docker container ids as before).
func (h Handle) String() string { return h.ID }

// Container is a managed runner as seen by List.
type Container struct {
	Handle
	Name    string
	Running bool
	Created time.Time
	// CacheToken is the runner's registry cache token ("" = none).
	CacheToken string
}

// Lifecycle starts, removes and waits for runners.
type Lifecycle interface {
	Start(ctx context.Context, s RunnerSpec) (Handle, error)
	// Remove must refuse runners not owned by owner (see OwnerKey).
	Remove(ctx context.Context, h Handle, owner string) error
	// Wait returns when the runner exits (or ctx ends).
	Wait(ctx context.Context, h Handle) error
}

// Inventory enumerates managed runner containers.
type Inventory interface {
	// List returns all containers owned by owner.
	List(ctx context.Context, owner string) ([]Container, error)
	// CountManaged returns all running managed runners (all profiles) in
	// this backend's InventoryScope.
	CountManaged(ctx context.Context) (int, error)
	// InventoryScope names what CountManaged counts: backends sharing one
	// (e.g. sysbox-runc and runc on the same Docker engine) count the same
	// runners, so a caller counts each scope once.
	InventoryScope() string
}

// ErrNotFound is returned by fakes for missing containers.
var ErrNotFound = errors.New("container not found")
