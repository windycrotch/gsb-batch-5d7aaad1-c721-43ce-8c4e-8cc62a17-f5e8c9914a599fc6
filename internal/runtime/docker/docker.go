// Package runtime starts and removes per-job runner containers via the Docker API.
package docker

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"github.com/bigbadbyte/runbox/internal/brand"
	"io"
	"net/netip"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bigbadbyte/runbox/internal/runtime"

	"github.com/docker/docker/api/types/blkiodev"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/registry"
	dockerclient "github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
)

// legacyOwner maps containers created before profiles existed (no owner label)
// to the default profile, so an upgrade adopts its own running runners.
func ownerOf(labels map[string]string) string {
	if o := label(labels, LabelOwner); o != "" {
		return o
	}
	if managed(labels) && label(labels, LabelScaleSet) != "" {
		return runtime.OwnerKey("default", label(labels, LabelScaleSet))
	}
	return ""
}

// managed: the container is a runner (or holder) of some runbox daemon.
func managed(labels map[string]string) bool { return label(labels, LabelManaged) == "true" }

// Docker is the Docker Engine client the Docker backends use.
type Docker struct {
	c *dockerclient.Client
	// readRoot reads a file inside a container's root (tests swap it).
	readRoot func(root, path string) ([]byte, error)
}

// NewDocker connects using DOCKER_HOST or the default socket. Extra client
// options are applied after those defaults (tests point the client at a fake
// Engine API with dockerclient.WithHost / WithVersion); production callers
// pass none.
func NewDocker(opts ...dockerclient.Opt) (*Docker, error) {
	base := []dockerclient.Opt{dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation()}
	c, err := dockerclient.NewClientWithOpts(append(base, opts...)...)
	if err != nil {
		return nil, err
	}
	return &Docker{c: c, readRoot: readInRoot}, nil
}

// Preflight verifies the runtime, network and image (p.Image, pulled with
// p.Auth when missing or p.Pull) exist before any job is accepted.
func (d *Docker) Preflight(ctx context.Context, runtimeName string, p runtime.PreflightSpec) error {
	info, err := d.c.Info(ctx)
	if err != nil {
		return fmt.Errorf("docker info: %w", err)
	}
	if _, ok := info.Runtimes[runtimeName]; !ok {
		names := make([]string, 0, len(info.Runtimes))
		for n := range info.Runtimes {
			names = append(names, n)
		}
		sort.Strings(names)
		hint := ""
		if runtimeName == "sysbox-runc" {
			hint = "; install sysbox"
		}
		return fmt.Errorf("docker runtime %q not registered (have: %s)%s", runtimeName, strings.Join(names, ", "), hint)
	}
	if _, err := d.c.NetworkInspect(ctx, p.Network, networkInspectOptions()); err != nil {
		return fmt.Errorf("docker network %q: %w (run deploy/setup-network.sh)", p.Network, err)
	}
	return d.EnsureImage(ctx, p.Image, p.Pull, p.Auth)
}

// EnsureImage: img is present, pulled first if pull is set or it is
// missing (a config naming a new runner image must not crash-loop the
// daemon until someone pulls it by hand).
// With auth (rfc GHA-028) the pull authenticates to the image's registry
// (dockerd sends it to that registry only); errors never contain it.
func (d *Docker) EnsureImage(ctx context.Context, img string, pull bool, auth runtime.ImageAuth) error {
	if !pull {
		_, err := d.c.ImageInspect(ctx, img)
		if err == nil {
			return nil
		}
		if !errdefs.IsNotFound(err) {
			return fmt.Errorf("runner image %s: %w", img, err)
		}
	}
	opts, err := pullOptions(auth)
	if err != nil {
		return err
	}
	rc, err := d.c.ImagePull(ctx, img, opts)
	who := ""
	if auth.Username != "" {
		who = " (as " + auth.Username + ")"
	}
	if err != nil && pull {
		return fmt.Errorf("pull %s%s: %w", img, who, err)
	}
	if err != nil {
		return fmt.Errorf("runner image %s not present, and pulling it%s failed: %w", img, who, err)
	}
	_, _ = io.Copy(io.Discard, rc)
	rc.Close()
	if _, err := d.c.ImageInspect(ctx, img); err != nil {
		return fmt.Errorf("runner image %s not present after the pull: %w", img, err)
	}
	return nil
}

// pullOptions: RegistryAuth from auth (none for an anonymous pull).
func pullOptions(auth runtime.ImageAuth) (image.PullOptions, error) {
	if auth.Username == "" {
		return image.PullOptions{}, nil
	}
	enc, err := registry.EncodeAuthConfig(registry.AuthConfig{Username: auth.Username, Password: auth.Password})
	if err != nil {
		return image.PullOptions{}, errors.New("runner image credentials: cannot encode")
	}
	return image.PullOptions{RegistryAuth: enc}, nil
}

// CheckContract verifies the image declares the driver's contract. An image
// without the label is accepted with no check (custom images), so existing
// setups keep working; a DIFFERENT contract is an error.
func (d *Docker) CheckContract(ctx context.Context, img, want string) error {
	if want == "" {
		return nil
	}
	insp, err := d.c.ImageInspect(ctx, img)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", img, err)
	}
	got := ""
	if insp.Config != nil {
		got = label(insp.Config.Labels, LabelContract)
	}
	if got != "" && got != want {
		return fmt.Errorf("runner image %s implements %q, but the driver needs %q", img, got, want)
	}
	return nil
}

// CheckRuntimeSupport: the runner image must declare the runtime in
// LabelRuntimes (missing label = sysbox-runc only, the images before rfc
// GHA-017).
func (d *Docker) CheckRuntimeSupport(ctx context.Context, img, runtimeName string) error {
	insp, err := d.c.ImageInspect(ctx, img)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", img, err)
	}
	have := "sysbox-runc"
	if insp.Config != nil && label(insp.Config.Labels, LabelRuntimes) != "" {
		have = label(insp.Config.Labels, LabelRuntimes)
	}
	for _, r := range strings.Split(have, ",") {
		if strings.TrimSpace(r) == runtimeName {
			return nil
		}
	}
	return fmt.Errorf("runner image %s supports runtimes %q (label %s), not %q; use a runner image that supports it (>= the release that added it)",
		img, have, LabelRuntimes, runtimeName)
}

// EnvConfined tells the image's entrypoint it runs in a Confined
// container: delegate cgroups and re-protect /proc before dockerd.
// legacyEnvConfined: what runner images up to 0.23.0 read.
const (
	EnvConfined       = brand.EnvPrefix + "CONFINED"
	legacyEnvConfined = "GHA_RUNNER_CONFINED"
)

// Variant is how a Docker backend runs its containers (rfc GHA-017).
type Variant struct {
	Backend    string // runner.runtime name, recorded in LabelRuntime
	OCIRuntime string // Docker runtime name (sysbox-runc, runc)
	// Privileged: every capability, device and host path (not used by the
	// shipped backends; runc runs Confined).
	Privileged bool
	// Confined (rfc GHA-017): what the runner's own dockerd and nested
	// namespaces (bwrap) need, without host devices: all capabilities but
	// SYS_MODULE, SYS_RAWIO, SYS_BOOT; seccomp, AppArmor and the /proc, /sys
	// masks lifted (the image's entrypoint re-protects /proc and delegates
	// cgroups, told by RUNBOX_CONFINED=1); Docker's default device
	// cgroup kept, so no block device is visible or creatable.
	Confined bool
	// DockerVolume: give /var/lib/docker its own volume (removed with the
	// container) unless a disk cap provides one; nested overlay2 can't run
	// on the container's overlay root. Sysbox provides it itself.
	DockerVolume bool
}

// Start creates and starts a runner container in variant v. The container is NOT auto-removed by
// Docker, so its exit can be observed; the scaler removes it.
func (d *Docker) Start(ctx context.Context, v Variant, s runtime.RunnerSpec) (string, error) {
	baseImage := s.Image
	if err := d.stickyStart(ctx, &s); err != nil {
		return "", err
	}
	cfg := containerConfig(s)
	if s.Sticky != "" {
		base, err := d.c.ImageInspect(ctx, baseImage)
		if err != nil {
			return "", fmt.Errorf("inspect %s: %w", baseImage, err)
		}
		setLabel(cfg.Labels, LabelSticky, s.Sticky)
		setLabel(cfg.Labels, LabelStickyBase, base.ID)
	}
	if v.Backend != "" {
		setLabel(cfg.Labels, LabelRuntime, v.Backend)
	}
	if v.Confined {
		cfg.Env = append(cfg.Env, EnvConfined+"=1", legacyEnvConfined+"=1")
	}
	created, err := d.c.ContainerCreate(ctx, cfg, hostConfig(v, s), nil, nil, s.Name)
	if err != nil {
		return "", fmt.Errorf("create %s: %w", s.Name, err)
	}
	if err := d.c.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		_ = d.Remove(context.WithoutCancel(ctx), created.ID, s.Owner)
		return "", fmt.Errorf("start %s: %w", s.Name, err)
	}
	return created.ID, nil
}

// containerConfig builds the container config: image, hostname, env and the
// ownership labels.
func containerConfig(s runtime.RunnerSpec) *container.Config {
	cfg := &container.Config{
		Entrypoint: s.Entrypoint,
		Image:      s.Image,
		Hostname:   s.Name,
		Env:        containerEnv(s),
		Labels:     map[string]string{},
	}
	for k, v := range map[string]string{LabelManaged: "true", LabelOwner: s.Owner, LabelProfile: s.Profile,
		LabelScaleSet: s.ScaleSet, LabelRunner: s.Name} {
		setLabel(cfg.Labels, k, v)
	}
	if s.RegistryCache.Token != "" {
		setLabel(cfg.Labels, LabelCacheToken, s.RegistryCache.Token)
	}
	return cfg
}

// containerEnv is the runner env (runtime.RunnerEnv: the same for every
// backend).
func containerEnv(s runtime.RunnerSpec) []string { return runtime.RunnerEnv(s) }

// registryCacheEnv: see runtime.RegistryCacheEnv.
func registryCacheEnv(g runtime.CacheSpec) []string { return runtime.RegistryCacheEnv(g) }

// hostConfig builds the host config: runtime, network, resource and IO
// limits, logging and bind mounts. Privileged only for a variant that needs
// it (runc, behind root runner.allowedRuntimes); never the host docker
// socket, no host namespaces.
func hostConfig(v Variant, s runtime.RunnerSpec) *container.HostConfig {
	hc := &container.HostConfig{
		Runtime:     v.OCIRuntime,
		NetworkMode: container.NetworkMode(s.Network),
		Privileged:  v.Privileged,
		Resources: container.Resources{
			NanoCPUs:     int64(s.CPUs * 1e9),
			Memory:       s.MemoryMB * 1024 * 1024,
			MemorySwap:   s.MemoryMB * 1024 * 1024, // no swap beyond the limit
			PidsLimit:    &s.PidsLimit,
			CgroupParent: s.Slice,
			CPUShares:    s.CPUShares,
			// memory.low: protected from reclaim up to this
			MemoryReservation: s.MemoryLowMB * 1024 * 1024,
		},
		DNS:           s.DNS,
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled},
		LogConfig: container.LogConfig{
			Type:   "json-file",
			Config: map[string]string{"max-size": "20m", "max-file": "2"},
		},
	}
	applyIOLimits(&hc.Resources, s.IOLimits)
	hc.Mounts = bindMounts(s)
	if v.Confined {
		hc.CapAdd = []string{"ALL"}
		hc.CapDrop = []string{"SYS_MODULE", "SYS_RAWIO", "SYS_BOOT"}
		hc.SecurityOpt = []string{"seccomp=unconfined", "apparmor=unconfined"}
		// the CLI's --security-opt systempaths=unconfined: no /proc, /sys masks
		hc.MaskedPaths, hc.ReadonlyPaths = []string{}, []string{}
	}
	applySandbox(hc, s.Sandbox)
	if sm := stickyMounts(s); len(sm) > 0 {
		hc.Mounts = append(sm, hc.Mounts...)
	} else if v.DockerVolume && !mounted(hc.Mounts, "/var/lib/docker") {
		hc.Mounts = append([]mount.Mount{{Type: mount.TypeVolume, Target: "/var/lib/docker"}}, hc.Mounts...)
	}
	return hc
}

// applySandbox: runner.sandbox (rfc GHA-026) for a container. Unset keys
// leave the host config exactly as before.
func applySandbox(hc *container.HostConfig, sb runtime.SandboxSpec) {
	if sb.TmpMB > 0 {
		opt := "rw,nosuid,nodev,size=" + strconv.FormatInt(sb.TmpMB, 10) + "m,mode=1777"
		if sb.TmpNoexec {
			opt += ",noexec"
		}
		hc.Tmpfs = map[string]string{"/tmp": opt}
	}
	if sb.ShmMB > 0 {
		hc.ShmSize = sb.ShmMB << 20
	}
	// read-only paths: appended to Docker's own list (setting the field
	// replaces Docker's defaults: /proc/sys etc. are then read-only only if
	// listed, so keep them listed). Confined runc lifts the masks on purpose
	// and its image re-protects /proc; its read-only paths are added after.
	if len(sb.ReadOnly) > 0 {
		if hc.ReadonlyPaths == nil {
			hc.ReadonlyPaths = append([]string{}, dockerReadonlyPaths...)
		}
		hc.ReadonlyPaths = append(hc.ReadonlyPaths, sb.ReadOnly...)
	}
}

// dockerReadonlyPaths: Docker's default read-only paths (moby
// oci.DefaultSpec, 2026): kept when runner.sandbox.readOnly adds paths.
var dockerReadonlyPaths = []string{"/proc/bus", "/proc/fs", "/proc/irq", "/proc/sys", "/proc/sysrq-trigger"}

// applyIOLimits sets the blkio throttles (only with a device) and weight;
// zero values leave Docker's defaults.
func applyIOLimits(r *container.Resources, l runtime.IOLimits) {
	if l.IODev != "" {
		r.BlkioDeviceReadBps = throttle(l.IODev, l.IOReadBps)
		r.BlkioDeviceWriteBps = throttle(l.IODev, l.IOWriteBps)
		r.BlkioDeviceReadIOps = throttle(l.IODev, l.IOReadIOPS)
		r.BlkioDeviceWriteIOps = throttle(l.IODev, l.IOWriteIOPS)
	}
	if l.IOWeight > 0 {
		r.BlkioWeight = l.IOWeight
	}
}

// throttle returns a one-device throttle list, or nil for rate 0 (unlimited).
func throttle(dev string, rate uint64) []*blkiodev.ThrottleDevice {
	if rate == 0 {
		return nil
	}
	return []*blkiodev.ThrottleDevice{{Path: devPath(dev), Rate: rate}}
}

// bindMounts returns the container's bind mounts in order: capped disk dirs,
// volumes, then job slots (rslave).
func bindMounts(s runtime.RunnerSpec) []mount.Mount {
	var ms []mount.Mount
	if s.DiskDocker != "" {
		ms = append(ms, mount.Mount{Type: mount.TypeBind, Source: s.DiskDocker, Target: "/var/lib/docker"})
	}
	if s.DiskWork != "" {
		ms = append(ms, mount.Mount{Type: mount.TypeBind, Source: s.DiskWork, Target: "/home/runner/_work"})
	}
	for _, vm := range s.Mounts {
		ms = append(ms, mount.Mount{Type: mount.TypeBind, Source: vm.Source, Target: vm.Target, ReadOnly: vm.ReadOnly})
	}
	for _, js := range s.JobSlots {
		// rslave: the directory mounted onto the slot later (on JobStarted) shows up inside.
		ms = append(ms, mount.Mount{Type: mount.TypeBind, Source: js.Slot, Target: js.Mount,
			BindOptions: &mount.BindOptions{Propagation: mount.PropagationRSlave}})
	}
	return ms
}

// Remove force-removes a runner container and its anonymous volumes. Missing is not
// an error. It refuses to touch any container that does not carry the managed label
// for owner, so a bad ID can never take down an unrelated (production) container
// or another profile's runner.
func (d *Docker) Remove(ctx context.Context, id, owner string) error {
	if _, exists, err := d.Owned(ctx, id, owner); err != nil || !exists {
		return err
	}
	if insp, err := d.c.ContainerInspect(ctx, id); err == nil && insp.Config != nil && label(insp.Config.Labels, LabelSticky) != "" {
		if err := d.stickyKeep(ctx, id, insp); err != nil {
			return err // retried like any failed removal: the state isn't lost
		}
	}
	err := d.c.ContainerRemove(ctx, id, container.RemoveOptions{Force: true, RemoveVolumes: true}) // named sticky volumes stay
	if err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	return nil
}

// Owned: the runner name of container id and whether it exists; an error
// unless it is a managed runner container of owner (Remove's guard; the
// host runtime checks a runner's holder with it before stopping the runner).
func (d *Docker) Owned(ctx context.Context, id, owner string) (string, bool, error) {
	insp, err := d.c.ContainerInspect(ctx, id)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return "", false, nil
		}
		return "", false, err
	}
	if insp.Config == nil || !managed(insp.Config.Labels) || ownerOf(insp.Config.Labels) != owner {
		return "", true, fmt.Errorf("refusing to remove %s (%s): not a runner container of %s", short(id), insp.Name, owner)
	}
	return firstNonEmpty(label(insp.Config.Labels, LabelRunner), strings.TrimPrefix(insp.Name, "/")), true, nil
}

// List returns managed containers owned by owner (labelled by 1.x or 0.2x).
func (d *Docker) List(ctx context.Context, owner string) ([]runtime.Container, error) {
	cs, err := d.listManaged(ctx, false)
	if err != nil {
		return nil, err
	}
	out := make([]runtime.Container, 0, len(cs))
	for _, c := range cs {
		if ownerOf(c.Labels) != owner {
			continue
		}
		name := label(c.Labels, LabelRunner)
		if name == "" && len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		out = append(out, runtime.Container{
			Handle:     runtime.Handle{Backend: label(c.Labels, LabelRuntime), ID: c.ID},
			Name:       name,
			Running:    c.State == "running",
			Created:    time.Unix(c.Created, 0),
			CacheToken: firstNonEmpty(label(c.Labels, LabelCacheToken), c.Labels[labelCacheTokenOld]),
		})
	}
	return out, nil
}

// listManaged lists containers with the managed label under either name
// (one query each; Docker ANDs label filters), each container once, in
// the order the engine returned them.
func (d *Docker) listManaged(ctx context.Context, runningOnly bool) ([]container.Summary, error) {
	var out []container.Summary
	seen := map[string]bool{}
	for _, k := range []string{LabelManaged, legacyKey(LabelManaged)} {
		f := filters.NewArgs(filters.Arg("label", k+"=true"))
		if runningOnly {
			f.Add("status", "running")
		}
		cs, err := d.c.ContainerList(ctx, container.ListOptions{All: !runningOnly, Filters: f})
		if err != nil {
			return nil, err
		}
		for _, c := range cs {
			if !seen[c.ID] {
				seen[c.ID] = true
				out = append(out, c)
			}
		}
	}
	return out, nil
}

// ContainerIP returns the container's IPv4 address on network (rfc
// GHA-018: the DNS forwarder knows runners by address).
func (d *Docker) ContainerIP(ctx context.Context, id, network string) (netip.Addr, error) {
	insp, err := d.c.ContainerInspect(ctx, id)
	if err != nil {
		return netip.Addr{}, err
	}
	if insp.NetworkSettings != nil {
		if ep, ok := insp.NetworkSettings.Networks[network]; ok && ep != nil {
			if ip, err := netip.ParseAddr(ep.IPAddress); err == nil {
				return ip, nil
			}
		}
	}
	return netip.Addr{}, fmt.Errorf("container %s has no address on network %s", short(id), network)
}

// Pid returns the host pid of the container's init process.
func (d *Docker) Pid(ctx context.Context, id string) (int, error) {
	insp, err := d.c.ContainerInspect(ctx, id)
	if err != nil {
		return 0, err
	}
	if insp.State == nil || !insp.State.Running {
		return 0, fmt.Errorf("container %s is not running", short(id))
	}
	return insp.State.Pid, nil
}

// CountManaged counts running managed runner containers across all profiles.
func (d *Docker) CountManaged(ctx context.Context) (int, error) {
	cs, err := d.listManaged(ctx, true)
	if err != nil {
		return 0, err
	}
	return len(cs), nil
}

// Wait blocks until the container stops.
func (d *Docker) Wait(ctx context.Context, id string) error {
	okC, errC := d.c.ContainerWait(ctx, id, container.WaitConditionNotRunning)
	select {
	case <-okC:
		return nil
	case err := <-errC:
		if errdefs.IsNotFound(err) {
			return nil
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// devPath turns "major:minor" into the /dev/block/<maj:min> path Docker
// accepts for blkio limits.
func devPath(majmin string) string { return "/dev/block/" + majmin }

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}

// ReadFile copies one small file out of a container via the Docker API (works
// on exited containers, needs no capabilities). Max 1 MiB. Where the API
// can't (sysbox-runc with a bind mount on a directory of the image: "mkdirat
// ...: directory not empty"), a running container's file is read through its
// root, /proc/<pid>/root, confined to it.
func (d *Docker) ReadFile(ctx context.Context, id, path string) ([]byte, error) {
	rc, _, err := d.c.CopyFromContainer(ctx, id, path)
	if err != nil {
		pid, perr := d.Pid(ctx, id)
		if perr != nil {
			return nil, err
		}
		return d.readRoot(fmt.Sprintf("/proc/%d/root", pid), path)
	}
	defer rc.Close()
	tr := tar.NewReader(rc)
	if _, err := tr.Next(); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(tr, 1<<20))
}

// mounted: some mount already provides target (a disk cap's dir or a
// configured volume, e.g. a cloned one): no anonymous volume on top.
func mounted(ms []mount.Mount, target string) bool {
	for _, m := range ms {
		if filepath.Clean(m.Target) == target {
			return true
		}
	}
	return false
}
