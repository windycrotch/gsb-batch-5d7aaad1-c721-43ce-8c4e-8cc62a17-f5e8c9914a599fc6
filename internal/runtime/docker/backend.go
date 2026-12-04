package docker

import (
	"context"
	"fmt"
	"net/netip"
	"sync"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

// Backend runs runners as Docker containers under one OCI runtime
// (rfc GHA-022). The Docker client is opened lazily, so registering the
// backend at init needs no Docker daemon.
type Backend struct {
	name     string // runner.runtime value
	v        Variant
	caps     runtime.Capabilities
	mu       sync.Mutex
	docker   *Docker
	dialOpts func() (*Docker, error)
}

// dockerNames: the runner.runtime names whose runners are containers
// (List skips other kinds' labelled containers, e.g. host runners' holders).
var dockerNames = map[string]bool{}

// Backend names.
const (
	SysboxName = "sysbox-runc" // default: Docker + Sysbox
	RuncName   = "runc"        // Docker + runc, privileged (rfc GHA-017)
)

func init() {
	runtime.Register(NewBackend(SysboxName, Variant{OCIRuntime: "sysbox-runc"}, runtime.Capabilities{
		Isolation: runtime.IsolationContainerUserns, HostKernel: true, NestedDocker: true,
		// Sysbox's mount interception breaks a proc mount after pivot_root into
		// a fresh tmpfs (bwrap); see rfc GHA-017.
		NestedNamespaces: false,
		LiveVolumes:      true, StartVolumes: true, NoexecVolumes: true,
		DiskCap: true, ClonedVolumes: true, Floors: true, IOLimits: true, Stats: true, Sticky: true,
	}))
	// Confined (Variant): the runner's dockerd and bwrap work, host devices,
	// /sys and module loading stay out of reach; no user namespace, so no
	// ID-mapped per-job volumes, and a deliberate escape with SYS_ADMIN is
	// not stopped: hence root runner.allowedRuntimes (rfc GHA-017).
	runtime.Register(NewBackend(RuncName, Variant{OCIRuntime: "runc", Confined: true, DockerVolume: true}, runtime.Capabilities{
		Isolation: runtime.IsolationContainer, HostKernel: true, NestedDocker: true, NestedNamespaces: true,
		LiveVolumes: false, StartVolumes: true, NoexecVolumes: true,
		DiskCap: true, ClonedVolumes: true, Floors: true, IOLimits: true, Stats: true, Sticky: true,
	}))
}

// NewBackend returns a Docker backend running containers in variant v.
func NewBackend(name string, v Variant, caps runtime.Capabilities) *Backend {
	v.Backend = name
	dockerNames[name] = true
	return &Backend{name: name, v: v, caps: caps, dialOpts: func() (*Docker, error) { return NewDocker() }}
}

// Name implements runtime.Backend.
func (b *Backend) Name() string { return b.name }

// Capabilities implements runtime.Backend.
func (b *Backend) Capabilities() runtime.Capabilities { return b.caps }

// OCIRuntime is the Docker runtime name this backend starts containers with.
func (b *Backend) OCIRuntime() string { return b.v.OCIRuntime }

// Client returns the shared Docker client (opened on first use).
func (b *Backend) Client() (*Docker, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.docker != nil {
		return b.docker, nil
	}
	d, err := b.dialOpts()
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	b.docker = d
	return d, nil
}

// UseClient makes the backend use d (tests: a fake Engine API).
func (b *Backend) UseClient(d *Docker) {
	b.mu.Lock()
	b.docker = d
	b.mu.Unlock()
}

// Preflight implements runtime.Backend: OCI runtime registered, network and
// image present, image contract matches the CI driver.
func (b *Backend) Preflight(ctx context.Context, p runtime.PreflightSpec) error {
	d, err := b.Client()
	if err != nil {
		return err
	}
	if err := d.Preflight(ctx, b.v.OCIRuntime, p); err != nil {
		return err
	}
	if b.name != SysboxName {
		if err := d.CheckRuntimeSupport(ctx, p.Image, b.name); err != nil {
			return err
		}
	}
	return d.CheckContract(ctx, p.Image, p.Contract)
}

// Start implements runtime.Lifecycle under this backend's OCI runtime.
func (b *Backend) Start(ctx context.Context, s runtime.RunnerSpec) (runtime.Handle, error) {
	d, err := b.Client()
	if err != nil {
		return runtime.Handle{}, err
	}
	id, err := d.Start(ctx, b.v, s)
	if err != nil {
		return runtime.Handle{}, err
	}
	return b.handle(id), nil
}

// handle wraps a container id of this backend.
func (b *Backend) handle(id string) runtime.Handle { return runtime.Handle{Backend: b.name, ID: id} }

// Wait implements runtime.Lifecycle.
func (b *Backend) Wait(ctx context.Context, h runtime.Handle) error {
	return b.with(func(d *Docker) error { return d.Wait(ctx, h.ID) })
}

// Remove implements runtime.Lifecycle.
func (b *Backend) Remove(ctx context.Context, h runtime.Handle, owner string) error {
	return b.with(func(d *Docker) error { return d.Remove(ctx, h.ID, owner) })
}

// List implements runtime.Inventory.
func (b *Backend) List(ctx context.Context, owner string) ([]runtime.Container, error) {
	d, err := b.Client()
	if err != nil {
		return nil, err
	}
	cs, err := d.List(ctx, owner)
	out := cs[:0]
	for _, c := range cs {
		if c.Backend == "" { // started before rfc GHA-017 recorded it: sysbox-runc
			c.Backend = SysboxName
		}
		if dockerNames[c.Backend] { // never another kind's (host runners' holders)
			out = append(out, c)
		}
	}
	return out, err
}

// InventoryScope implements runtime.Inventory: every Docker backend counts
// the same engine's managed containers.
func (b *Backend) InventoryScope() string { return "docker" }

// CountManaged implements runtime.Inventory.
func (b *Backend) CountManaged(ctx context.Context) (int, error) {
	d, err := b.Client()
	if err != nil {
		return 0, err
	}
	return d.CountManaged(ctx)
}

// ReadFile implements runtime.FileReader.
func (b *Backend) ReadFile(ctx context.Context, h runtime.Handle, path string) ([]byte, error) {
	d, err := b.Client()
	if err != nil {
		return nil, err
	}
	return d.ReadFile(ctx, h.ID, path)
}

// Pid implements runtime.PidSource (host-kernel containers).
func (b *Backend) Pid(ctx context.Context, h runtime.Handle) (int, error) {
	d, err := b.Client()
	if err != nil {
		return 0, err
	}
	return d.Pid(ctx, h.ID)
}

// ImageInfo implements runtime.ImageInspector.
func (b *Backend) ImageInfo(ctx context.Context, h runtime.Handle) (runtime.ImageInfo, error) {
	d, err := b.Client()
	if err != nil {
		return runtime.ImageInfo{}, err
	}
	return d.ImageInfo(ctx, h.ID)
}

// StickyReset implements runtime.StickyResetter.
func (b *Backend) StickyReset(ctx context.Context, key string) error {
	return b.with(func(d *Docker) error { return d.StickyReset(ctx, key) })
}

// Addr implements runtime.Addresser.
func (b *Backend) Addr(ctx context.Context, h runtime.Handle, network string) (netip.Addr, error) {
	d, err := b.Client()
	if err != nil {
		return netip.Addr{}, err
	}
	return d.ContainerIP(ctx, h.ID, network)
}

// Attacher implements runtime.VolumeAttacher: ID-mapped mounts into the
// container's user namespace (host kernel, Linux), resolved by its init pid.
func (b *Backend) Attacher(ctx context.Context, h runtime.Handle) (func(*runtime.JobVolume, string, []string) (string, error), error) {
	pid, err := b.Pid(ctx, h)
	if err != nil {
		return nil, err
	}
	return func(v *runtime.JobVolume, runner string, key []string) (string, error) {
		return v.Attach(runner, key, pid)
	}, nil
}

func (b *Backend) with(f func(*Docker) error) error {
	d, err := b.Client()
	if err != nil {
		return err
	}
	return f(d)
}

// Compile-time checks: the backend and its optional abilities.
var (
	_ runtime.Backend        = (*Backend)(nil)
	_ runtime.FileReader     = (*Backend)(nil)
	_ runtime.PidSource      = (*Backend)(nil)
	_ runtime.ImageInspector = (*Backend)(nil)
	_ runtime.Addresser      = (*Backend)(nil)
	_ runtime.VolumeAttacher = (*Backend)(nil)
)
