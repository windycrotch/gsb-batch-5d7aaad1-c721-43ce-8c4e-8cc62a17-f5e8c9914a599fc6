package runtime

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"sync"
)

// Backend is one runner runtime (rfc GHA-022): what `runner.runtime` names.
// Each backend registers itself with Register; adding a runtime (runc, host,
// kata, microvm, kvm, ...) is a new package plus registration, with no
// changes to the scaler, config or metrics. A backend declares what it can
// do (Capabilities); config load rejects features it lacks. Optional
// abilities (VolumeAttacher, FileReader, PidSource, Addresser) are separate
// interfaces a backend implements only if its Capabilities say so; callers
// type-assert and fall back.
type Backend interface {
	Name() string
	Capabilities() Capabilities
	Preflight(ctx context.Context, p PreflightSpec) error
	Lifecycle
	Inventory
}

// PreflightSpec is what a backend checks before any job is accepted.
type PreflightSpec struct {
	Network, Image string
	Pull           bool
	Contract       string // CI driver image contract ("" = not checked)
	Auth           ImageAuth
}

// ImageAuth: registry credentials for pulling the runner image (rfc
// GHA-028). Zero value = anonymous. Used by the daemon only.
type ImageAuth struct{ Username, Password string }

// Isolation is how a runner is separated from the host.
type Isolation string

// Isolation levels.
const (
	IsolationContainerUserns Isolation = "container+userns" // user namespace: root inside is not root outside
	IsolationContainer       Isolation = "container"        // namespaces only (e.g. privileged runc)
	IsolationProcess         Isolation = "process"          // runner on the host (sandbox only)
	IsolationVM              Isolation = "vm"               // own kernel (kata, microvm, kvm)
)

// Capabilities is what a backend can ever do. Config load intersects it with
// the OS's (config.HostCapabilities) and rejects configured features that
// are missing, naming the key.
type Capabilities struct {
	Isolation        Isolation
	HostKernel       bool // job processes live in the host kernel
	NestedDocker     bool // dockerd inside the runner
	NestedNamespaces bool // bwrap-style user/mount/pid namespaces inside the job
	LiveVolumes      bool // per-job volumes attached after start (VolumeAttacher)
	StartVolumes     bool // shared/extra volumes at start
	NoexecVolumes    bool // noexec/nosuid/nodev honoured on volumes
	DiskCap          bool // runner.resources.max.diskMB
	ClonedVolumes    bool // volumes with source.clone: a per-runner host dir bound at start (rfc GHA-032)
	Floors           bool // rfc GHA-011 cpu.weight / memory.low
	IOLimits         bool // bandwidth/IOPS limits
	Stats            bool // per-runner resource metrics (PidSource + host cgroups)
	Sticky           bool // runner.sticky: a runner's state kept for the next (rfc GHA-026)
	DaemonRoot       bool // runner starts need root (mounts, units): with user:, the root parent serves them (rfc GHA-026)
}

// VolumeAttacher attaches per-job volumes into a running runner (repo,
// workflow). Container backends in the host kernel do it with an ID-mapped
// mount into the runner's user namespace. Attacher prepares one runner (e.g.
// resolves its namespace once); the returned function attaches one volume
// for the job's key and returns the host directory attached.
type VolumeAttacher interface {
	Attacher(ctx context.Context, h Handle) (func(v *JobVolume, runner string, key []string) (string, error), error)
}

// FileReader reads a small file from inside a runner (running or exited).
type FileReader interface {
	ReadFile(ctx context.Context, h Handle, path string) ([]byte, error)
}

// PidSource gives the host pid of a runner's init (host-kernel backends
// only): resource metrics read its network counters.
type PidSource interface {
	Pid(ctx context.Context, h Handle) (int, error)
}

// StickyResetter drops a sticky key's kept state (rfc GHA-026): when a
// runner of it failed to start or was removed by a timeout (the state may
// be the cause), and on request (runbox -sticky-reset).
type StickyResetter interface {
	StickyReset(ctx context.Context, key string) error
}

// ImageInfo is what a runner was actually started from (logs, metrics):
// the reference asked for, the resolved image ID, and the runner image's
// own version and git revision (its io.github.bigbadbyte.runbox.runner-version /
// -revision labels; "" for images built before 0.21.1).
type ImageInfo struct {
	Ref, ID, Version, Revision string
}

// ImageInspector reports a runner's ImageInfo (backends that start runners
// from images).
type ImageInspector interface {
	ImageInfo(ctx context.Context, h Handle) (ImageInfo, error)
}

// Addresser gives a runner's address on a network (DNS forwarder, firewall).
type Addresser interface {
	Addr(ctx context.Context, h Handle, network string) (netip.Addr, error)
}

var (
	regMu    sync.RWMutex
	backends = map[string]Backend{}
)

// Register adds a backend under its name; called from init. Registering a
// name twice is a programming error.
func Register(b Backend) {
	regMu.Lock()
	defer regMu.Unlock()
	if _, dup := backends[b.Name()]; dup {
		panic("runtime: duplicate backend " + b.Name())
	}
	backends[b.Name()] = b
}

// Get returns the backend registered under name.
func Get(name string) (Backend, error) {
	regMu.RLock()
	defer regMu.RUnlock()
	if b, ok := backends[name]; ok {
		return b, nil
	}
	return nil, fmt.Errorf("runtime %q is not available (have: %s)", name, strings.Join(namesLocked(), ", "))
}

// CapabilitiesOf returns the capabilities of the backend registered under
// name (config validation: no backend package imports needed).
func CapabilitiesOf(name string) (Capabilities, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	b, ok := backends[name]
	if !ok {
		return Capabilities{}, false
	}
	return b.Capabilities(), true
}

// Names lists the registered backends, sorted (config enum, help, schema).
func Names() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	return namesLocked()
}

func namesLocked() []string {
	out := make([]string, 0, len(backends))
	for n := range backends {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
