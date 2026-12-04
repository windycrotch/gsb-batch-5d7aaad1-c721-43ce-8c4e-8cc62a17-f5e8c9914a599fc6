// Package host is the `host` runner runtime (rfc GHA-017): the runner is a
// process tree on the host, not a container. Each runner gets
//
//   - a root: an overlay of the runner image's root filesystem (unpacked
//     once per image id, read-only lower) and a per-runner upper layer, so a
//     job's rm -rf / or apt-get remove only touch its own copy;
//   - a network: the namespace of a tiny "holder" container on the runner
//     network (Docker's IPAM, firewall, DNS and labels; also what the
//     inventory, budget and adoption see);
//   - a systemd scope under the profile's slice with the resource limits and
//     a closed device policy (no block devices), started by systemd-run;
//   - fresh mount, pid, uts, ipc and cgroup namespaces, built by the
//     sandbox helper (this binary, mode host-runner) which pivots into the
//     root and execs the image's entrypoint.
//
// Not stopped (documented): a job using SYS_ADMIN deliberately (no user
// namespace). Hence root runner.allowedRuntimes.
package host

import (
	"context"
	"github.com/bigbadbyte/runbox/internal/brand"
	"io"
	"net/netip"
	"path/filepath"
	"sync"

	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/runtime/docker"
)

// envConfined: see docker.EnvConfined (the image's confine step; images
// up to 0.23.0 read legacyEnvConfined).
const (
	envConfined       = brand.EnvPrefix + "CONFINED"
	legacyEnvConfined = "GHA_RUNNER_CONFINED"
)

// Name is the runner.runtime value.
const Name = "host"

// Dir is where host runners live: rootfs/<image id>, runners/<name>. Not
// under the daemon's state dir (0700 for its user): the overlay's lower
// and upper are resolved for the runner's own users (uid 1001) too.
var Dir = "/var/lib/runbox-host-runners" // set from runner.sandbox.host.dir at start

// Engine is what the backend needs from Docker (holders, image export);
// a fake in tests.
type Engine interface {
	Holders
	Pid(ctx context.Context, id string) (int, error)
	ContainerIP(ctx context.Context, id, network string) (netip.Addr, error)
	// NetworkConfig: the runner network's gateway and prefix length (with
	// runner.sandbox.host.userns: the runner configures its own interface).
	NetworkConfig(ctx context.Context, network string) (gateway netip.Addr, prefixLen int, err error)
}

// Holders: the holder containers' lifecycle and ownership.
type Holders interface {
	StartHolder(ctx context.Context, backend string, s runtime.RunnerSpec, dockerDir string) (string, error)
	Owned(ctx context.Context, id, owner string) (name string, exists bool, err error)
	RunnerName(ctx context.Context, id string) (string, error)
	Remove(ctx context.Context, id, owner string) error
	List(ctx context.Context, owner string) ([]runtime.Container, error)
}

// Images is the image side of the engine.
type Images interface {
	InspectImage(ctx context.Context, img string) (docker.ImageInfo, error)
	ExportImage(ctx context.Context, img string, w io.Writer) error
	ResolvConf(ctx context.Context, id string) ([]byte, error)
}

// Sys is the host side: mounts and units (root, Linux); a fake in tests.
type Sys interface {
	MountOverlay(lower, upper, work, target string) error
	Unmount(target string) error
	// StartUnit starts u as a transient systemd service (resource limits,
	// closed device policy) and returns its main pid.
	StartUnit(u Unit) (int, error)
	// StopUnit stops the unit and waits until its processes are gone.
	StopUnit(name string) error
	// UnitActive reports whether the unit is still running.
	UnitActive(name string) bool
	// Check verifies the host can run host runners (systemd, overlayfs).
	Check() error
}

// Backend runs host runners.
type Backend struct {
	eng    func() (Engine, Images, error)
	sys    Sys  // checks only (Preflight); root operations go through root
	root   Root // Local, or the privilege helper's client after `user:`
	mu     sync.Mutex
	names  map[string]string // holder id -> runner name
	runMB  int64             // runner.sandbox.host.runMB (SetRunMB)
	userns Userns            // runner.sandbox.host.userns (SetUserns)
}

// SetRunMB sets the size of every host runner's /run (0 = unbounded).
func (b *Backend) SetRunMB(mb int64) { b.runMB = mb }

// SetUserns sets whether host runners run in a user namespace (rfc GHA-026
// §5), here and in the root side when it is this process (a root daemon).
func (b *Backend) SetUserns(u Userns) {
	b.userns = u
	if l, ok := b.root.(*Local); ok {
		l.Userns = u.Enabled
	}
}

// New returns a host backend using the Docker engine from eng (opened
// lazily) and root operations root (Local when the daemon is root).
func New(eng func() (Engine, Images, error), sys Sys, root Root) *Backend {
	return &Backend{eng: eng, sys: sys, root: root, names: map[string]string{}}
}

// UseRoot switches the root operations (the dropped daemon: the privilege
// helper's client).
func (b *Backend) UseRoot(r Root) { b.root = r }

// Name implements runtime.Backend.
func (b *Backend) Name() string { return Name }

// Capabilities implements runtime.Backend. No per-job volumes yet (they
// attach ID-mapped into a user namespace; host runners have none) and no
// disk cap (the overlay upper is a plain dir); both rejected at load.
func (b *Backend) Capabilities() runtime.Capabilities {
	// With runner.sandbox.host.userns the runner is in a user namespace:
	// root inside is not root outside (a deliberate escape is stopped), so
	// the confinement metric and warning treat it like sysbox-runc. Static
	// until SetUserns runs (config load, the README table), dynamic after.
	isolation := runtime.IsolationProcess
	if b.userns.Enabled {
		isolation = runtime.IsolationContainerUserns
	}
	return runtime.Capabilities{
		Isolation: isolation, HostKernel: true, NestedDocker: true, NestedNamespaces: true,
		LiveVolumes: false, StartVolumes: true, NoexecVolumes: true,
		DiskCap: false, Floors: true, IOLimits: false, Stats: true, DaemonRoot: true, Sticky: true,
	}
}

// InventoryScope implements runtime.Inventory: host runners are counted
// through their holders, which are Docker containers.
func (b *Backend) InventoryScope() string { return "docker" }

// runnerDir is a runner's own directory.
func runnerDir(name string) string { return filepath.Join(Dir, "runners", name) }
