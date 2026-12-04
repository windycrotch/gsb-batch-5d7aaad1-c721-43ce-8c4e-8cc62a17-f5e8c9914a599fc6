package host

import (
	"context"
	"fmt"
	"net/netip"
	"path/filepath"
	"strings"
	"time"

	"github.com/bigbadbyte/runbox/internal/hostnet"
	"github.com/bigbadbyte/runbox/internal/resources"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/runtime/host/sandbox"
)

// Unit is one host runner's transient systemd service.
type Unit struct {
	Name   string // unit name without .service
	Slice  string // profile slice ("" = system.slice)
	NetPid int    // join this process's network namespace (the holder)
	Argv   []string
	Limits runtime.ResourceLimits
}

// layout: a runner's directories under runnerDir(name).
type layout struct{ dir string }

func (l layout) upper() string  { return filepath.Join(l.dir, "upper") }
func (l layout) work() string   { return filepath.Join(l.dir, "work") }
func (l layout) merged() string { return filepath.Join(l.dir, "merged") }
func (l layout) docker() string { return filepath.Join(l.dir, "docker") } // the runner's own Docker data
func (l layout) spec() string   { return filepath.Join(l.dir, "sandbox.json") }

// Start implements runtime.Lifecycle: image, holder, root, unit.
func (b *Backend) Start(ctx context.Context, s runtime.RunnerSpec) (runtime.Handle, error) {
	eng, im, err := b.eng()
	if err != nil {
		return runtime.Handle{}, err
	}
	imageID, meta, err := b.rootfs(ctx, im, s.Image)
	if err != nil {
		return runtime.Handle{}, err
	}
	l := layout{runnerDir(s.Name)}
	if err := b.root.MakeDirs(s.Name); err != nil {
		return runtime.Handle{}, err
	}
	id, err := eng.StartHolder(ctx, Name, s, l.docker())
	if err != nil {
		_ = b.root.CleanupRoot(s.Name)
		return runtime.Handle{}, err
	}
	h := runtime.Handle{Backend: Name, ID: id}
	b.remember(id, s.Name)
	if err := b.startRunner(ctx, start{eng: eng, im: im, h: h, s: s, l: l, meta: meta, imageID: imageID}); err != nil {
		_ = b.root.CleanupRoot(s.Name)
		_ = eng.Remove(context.WithoutCancel(ctx), id, s.Owner)
		return runtime.Handle{}, err
	}
	return h, nil
}

// start is one runner start in progress.
type start struct {
	eng     Engine
	im      Images
	h       runtime.Handle
	s       runtime.RunnerSpec
	l       layout
	meta    imageMeta
	imageID string
}

// startRunner prepares the runner's root and starts its unit in the
// holder's network namespace.
func (b *Backend) startRunner(ctx context.Context, st start) error {
	pid, err := st.eng.Pid(ctx, st.h.ID)
	if err != nil {
		return err
	}
	sb := st.s.Sandbox
	argv := st.meta.Entrypoint
	if len(st.s.Entrypoint) > 0 { // diagnostics override, as for containers
		argv = st.s.Entrypoint
	}
	sp := sandbox.Spec{Root: st.l.merged(), Hostname: st.s.Name, Binds: binds(st.s, st.l), Env: env(st.meta.Env, st.s), Argv: argv,
		TmpMB: sb.TmpMB, TmpNoexec: sb.TmpNoexec, ShmMB: sb.ShmMB, RunMB: b.runMB, ReadOnly: sb.ReadOnly}
	var rc []byte
	if b.userns.Enabled {
		// The runner gets its own network namespace (rfc GHA-026 §5): the
		// helper moves the holder's interface into it and the runner
		// configures it. Its resolv.conf uses the runner's DNS list directly
		// (the holder's 127.0.0.11 is unreachable there). The uid range is
		// the root side's choice (Local.PrepareRoot), never the daemon's.
		if sp.Net, err = netFields(ctx, st); err != nil {
			return err
		}
		rc = resolvConf(st.s.DNS)
	} else if rc, err = st.im.ResolvConf(ctx, st.h.ID); err != nil || len(rc) == 0 {
		// The holder's file is under Docker's data dir, root's only: a
		// `user:` daemon can't read it. Same servers, built here (the
		// holder's network namespace reaches them).
		rc = resolvConf(st.s.DNS)
	}
	if len(rc) == 0 {
		return fmt.Errorf("runner %s: no DNS server (no runner DNS list, and no host upstream resolver: only loopback stubs)", st.s.Name)
	}
	if _, err := sandbox.Plan(sp); err != nil {
		return err
	}
	sticky := ""
	if st.s.Sticky != "" {
		sticky = StickyKey(st.s.Sticky)
	}
	if err := b.root.PrepareRoot(Prepare{Runner: st.s.Name, ImageID: st.imageID, Holder: st.h.ID,
		ResolvConf: string(rc), Hostname: st.s.Name, Spec: sp, Sticky: sticky}); err != nil {
		return err
	}
	return b.root.StartUnit(UnitRequest{Runner: st.s.Name, Unit: resources.HostUnit(st.h.ID), Slice: st.s.Slice,
		NetPid: pid, Limits: st.s.ResourceLimits})
}

// netFields: the interface, address, prefix and gateway of the holder's
// network namespace (the runner configures its own; rfc GHA-026 §5).
func netFields(ctx context.Context, st start) (*sandbox.NetSpec, error) {
	gw, plen, err := st.eng.NetworkConfig(ctx, st.s.Network)
	if err != nil {
		return nil, fmt.Errorf("userns runner network: %w", err)
	}
	ip, err := st.eng.ContainerIP(ctx, st.h.ID, st.s.Network)
	if err != nil {
		return nil, fmt.Errorf("userns runner address: %w", err)
	}
	// the holder's interface: Docker's eth0 (the only one for a container on
	// one bridge network).
	return &sandbox.NetSpec{If: "eth0", IP: ip.String(), PrefixLen: plen, GW: gw.String()}, nil
}

// resolvConf builds the runner's resolv.conf from its DNS list (the
// forwarder and host upstreams; the holder's 127.0.0.11 is unreachable in
// the runner's own network namespace). Empty list: the host's upstreams.
func resolvConf(dns []string) []byte {
	if len(dns) == 0 {
		return hostResolvConf()
	}
	var b strings.Builder
	for _, s := range dns {
		b.WriteString("nameserver " + s + "\n")
	}
	return []byte(b.String())
}

// hostDNS: the host's upstream resolvers by the rule the runner firewall
// allows on port 53 (hostnet.HostDNS: systemd-resolved's uplinks, else
// /etc/resolv.conf without loopback stubs, else Docker's "dns"; IPv4). A
// variable for tests.
var hostDNS = hostnet.HostDNS

// hostResolvConf: the host's upstream resolvers as a resolv.conf (nil: none).
func hostResolvConf() []byte {
	var out strings.Builder
	for _, ip := range hostDNS() {
		out.WriteString("nameserver " + ip.String() + "\n")
	}
	return []byte(out.String())
}

// HelperArg is the first argument of this binary in sandbox-helper mode.
const HelperArg = "host-runner-sandbox"

// binds: the runner's own Docker data, then volumes, then job slots
// (slave: per-job volumes attached later propagate in).
func binds(s runtime.RunnerSpec, l layout) []sandbox.Bind {
	out := []sandbox.Bind{{Source: l.docker(), Target: "/var/lib/docker"}}
	for _, m := range s.Mounts {
		out = append(out, sandbox.Bind{Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	for _, js := range s.JobSlots {
		out = append(out, sandbox.Bind{Source: js.Slot, Target: js.Mount, Slave: true})
	}
	return out
}

// env: the image's environment, overridden by the runner env (the same a
// runner container gets) and the hostname.
func env(image []string, s runtime.RunnerSpec) []string {
	m, order := map[string]string{}, []string{}
	set := func(kv string) {
		k, _, _ := strings.Cut(kv, "=")
		if _, ok := m[k]; !ok {
			order = append(order, k)
		}
		m[k] = kv
	}
	for _, kv := range image {
		set(kv)
	}
	for _, kv := range runtime.RunnerEnv(s) {
		set(kv)
	}
	set("HOSTNAME=" + s.Name)
	set(envConfined + "=1")
	set(legacyEnvConfined + "=1") // the image delegates cgroups and re-protects /proc (as for runc)
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, m[k])
	}
	return out
}

// Wait implements runtime.Lifecycle: until the runner's unit ends.
func (b *Backend) Wait(ctx context.Context, h runtime.Handle) error {
	unit := resources.HostUnit(h.ID)
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for b.root.UnitActive(unit) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
	return nil
}

// Remove implements runtime.Lifecycle: refuses runners of other owners
// (the holder carries the owner label), stops the unit, unmounts and
// deletes the root, removes the holder.
func (b *Backend) Remove(ctx context.Context, h runtime.Handle, owner string) error {
	eng, _, err := b.eng()
	if err != nil {
		return err
	}
	name, exists, err := eng.Owned(ctx, h.ID, owner)
	if err != nil || !exists {
		return err
	}
	if err := b.root.StopUnit(resources.HostUnit(h.ID)); err != nil {
		return err
	}
	if err := b.root.CleanupRoot(name); err != nil {
		return err
	}
	b.mu.Lock()
	delete(b.names, h.ID)
	b.mu.Unlock()
	return eng.Remove(ctx, h.ID, owner)
}

// List implements runtime.Inventory: this owner's holders.
func (b *Backend) List(ctx context.Context, owner string) ([]runtime.Container, error) {
	eng, _, err := b.eng()
	if err != nil {
		return nil, err
	}
	cs, err := eng.List(ctx, owner)
	out := cs[:0]
	for _, c := range cs {
		if c.Backend == Name {
			b.remember(c.ID, c.Name)
			c.Running = c.Running && b.root.UnitActive(resources.HostUnit(c.ID))
			out = append(out, c)
		}
	}
	return out, err
}

// CountManaged implements runtime.Inventory. Host runners' holders are
// managed Docker containers, counted in the shared "docker" scope by the
// Docker backends; a host-only daemon counts them here.
func (b *Backend) CountManaged(ctx context.Context) (int, error) {
	eng, _, err := b.eng()
	if err != nil {
		return 0, err
	}
	if c, ok := eng.(interface {
		CountManaged(context.Context) (int, error)
	}); ok {
		return c.CountManaged(ctx)
	}
	return 0, nil
}

// Pid implements runtime.PidSource: the holder's init (its network
// namespace is the runner's: per-runner network metrics).
func (b *Backend) Pid(ctx context.Context, h runtime.Handle) (int, error) {
	eng, _, err := b.eng()
	if err != nil {
		return 0, err
	}
	// With a user namespace, the runner's netns is its own (the holder's is
	// empty after the interface moved): the helper recorded the pid in a
	// root-owned file outside the runner's root.
	if b.userns.Enabled {
		if name, err := b.nameOf(ctx, h); err == nil {
			if pid, err := b.root.NetPid(name); err == nil {
				return pid, nil
			}
		}
	}
	return eng.Pid(ctx, h.ID)
}

// Addr implements runtime.Addresser: the holder's address.
func (b *Backend) Addr(ctx context.Context, h runtime.Handle, network string) (netip.Addr, error) {
	eng, _, err := b.eng()
	if err != nil {
		return netip.Addr{}, err
	}
	return eng.ContainerIP(ctx, h.ID, network)
}

// ReadFile implements runtime.FileReader: from the runner's root. The
// runner's name is its holder's (the holder carries the runner label).
func (b *Backend) ReadFile(ctx context.Context, h runtime.Handle, path string) ([]byte, error) {
	name, err := b.nameOf(ctx, h)
	if err != nil {
		return nil, err
	}
	return b.root.ReadFile(name, path)
}

// nameOf: the runner of holder h (cached; from Docker otherwise).
func (b *Backend) nameOf(ctx context.Context, h runtime.Handle) (string, error) {
	b.mu.Lock()
	n, ok := b.names[h.ID]
	b.mu.Unlock()
	if ok {
		return n, nil
	}
	eng, _, err := b.eng()
	if err != nil {
		return "", err
	}
	n, err = eng.RunnerName(ctx, h.ID)
	if err != nil || n == "" {
		return "", fmt.Errorf("host runner %s: %w", h.ID, runtime.ErrNotFound)
	}
	b.remember(h.ID, n)
	return n, nil
}

func (b *Backend) remember(id, name string) {
	b.mu.Lock()
	b.names[id] = name
	b.mu.Unlock()
}

// StickyReset implements runtime.StickyResetter.
func (b *Backend) StickyReset(_ context.Context, key string) error {
	return b.root.StickyReset(StickyKey(key))
}

// Compile-time checks.
var (
	_ runtime.Backend        = (*Backend)(nil)
	_ runtime.PidSource      = (*Backend)(nil)
	_ runtime.Addresser      = (*Backend)(nil)
	_ runtime.FileReader     = (*Backend)(nil)
	_ runtime.StickyResetter = (*Backend)(nil)
)
