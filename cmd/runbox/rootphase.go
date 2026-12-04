package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/bigbadbyte/runbox/internal/brand"
	"github.com/bigbadbyte/runbox/internal/hostpaths"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	dockerbackend "github.com/bigbadbyte/runbox/internal/runtime/docker"

	"golang.org/x/sys/unix"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/diskimg"
	"github.com/bigbadbyte/runbox/internal/netfw"
	"github.com/bigbadbyte/runbox/internal/privdrop"
	hostrt "github.com/bigbadbyte/runbox/internal/runtime/host"
	"github.com/bigbadbyte/runbox/internal/scaler"
	"github.com/bigbadbyte/runbox/internal/slices"
)

// rootPhase does the privileged setup (rfc GHA-009) before profiles start:
// network + firewall (detected; network.allow), runner slices, and dirs the
// dropped daemon needs. It is skipped in the dropped child (already done) and
// when not running as root (then the operator owns these, e.g. via the
// legacy setup-network.sh).
//
// checkOnly verifies instead of changing anything.
func rootPhase(ctx context.Context, dk *dockerbackend.Docker, res *config.Resolved, log *slog.Logger, checkOnly bool) (map[string]string, error) {
	if privdrop.IsChild() {
		return profileSlices(res), nil
	}
	if os.Geteuid() != 0 {
		log.Info("not root: skipping network/firewall/slice setup (expects them in place)")
		return nil, nil
	}
	if err := setupNetwork(ctx, dk, res, log, checkOnly); err != nil {
		return nil, err
	}
	if checkOnly {
		return nil, nil
	}
	sl, err := setupSlices(res, log)
	if err != nil {
		return nil, err
	}
	if err := setupCloneImages(res, log); err != nil { // before setupDirs chowns uri
		return nil, err
	}
	if err := setupDirs(res); err != nil {
		return nil, err
	}
	return sl, nil
}

// networks returns the distinct runner networks of all profiles.
func networks(res *config.Resolved) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range res.Profiles {
		if n := p.Run.Network; n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// hostPorts: ports on the bridge gateway IP runners may reach: the
// registry cache port, the port of a legacy runner.registryMirror that
// points at the bridge IP (deploy/registry-mirror), and the DNS forwarder
// (udp+tcp) when a runner config uses it. gw is the detected bridge gateway
// IP (only endpoints on that IP open a host port).
func hostPorts(res *config.Resolved, gw string) []netfw.HostPort {
	ports := netfw.TCP(cacheHostPorts(res, gw)...)
	return append(ports, dnsHostPorts(res, gw)...)
}

// dnsHostPorts: the forwarder's port, udp and tcp (rfc GHA-018).
func dnsHostPorts(res *config.Resolved, gw string) []netfw.HostPort {
	if !res.DNS.Enabled || !anyForwarder(res) {
		return nil
	}
	h, p, err := net.SplitHostPort(res.DNS.Listen)
	n, err2 := strconv.Atoi(p)
	if err != nil || err2 != nil || (gw != "" && h != gw) {
		return nil
	}
	return []netfw.HostPort{{Port: n, Proto: "tcp"}, {Port: n, Proto: "udp"}}
}

// cacheHostPorts: TCP ports of the registry cache and a legacy mirror on gw.
func cacheHostPorts(res *config.Resolved, gw string) []int {
	seen := map[int]bool{}
	var out []int
	add := func(hostport string) {
		h, p, err := net.SplitHostPort(hostport)
		if err != nil {
			return
		}
		n, err := strconv.Atoi(p)
		if err != nil || seen[n] || (gw != "" && h != gw) {
			return
		}
		seen[n] = true
		out = append(out, n)
	}
	if res.RegistryCache.Enabled {
		add(res.RegistryCache.Listen)
	}
	for _, p := range res.Profiles {
		if m := p.Config.Run.RegistryMirror; m != "" {
			if u, err := url.Parse(m); err == nil && u.Port() != "" {
				add(u.Host)
			}
		}
	}
	sort.Ints(out)
	return out
}

func setupNetwork(ctx context.Context, dk *dockerbackend.Docker, res *config.Resolved, log *slog.Logger, checkOnly bool) error {
	netfw.SetChainPrefix(os.Getenv(brand.EnvPrefix + "FW_CHAIN_PREFIX")) // scratch tests only
	h, allow, err := runnerNetwork(ctx, dk, res, checkOnly)
	if err != nil {
		return err
	}
	res.ResolveListen(h.Gateway) // rfc GHA-020: auto listen = this network's gateway
	if _, err := exec.LookPath("iptables"); err != nil {
		return errors.New("firewall: iptables not found")
	}
	if err := checkRunnerEndpoints(res, h, allow); err != nil {
		return err
	}
	ports := hostPorts(res, h.Gateway.String())
	fw, host, jumps := netfw.Rules(h, allow, ports)
	if checkOnly {
		if err := netfw.Check(netfw.IPTables, fw, host, jumps); err != nil {
			return fmt.Errorf("firewall: %w", err)
		}
		log.Info("firewall ok", "summary", netfw.Summary(h, allow, ports))
		return nil
	}
	if err := netfw.Apply(netfw.IPTables, fw, host, jumps); err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	log.Info("firewall set up", "summary", netfw.Summary(h, allow, ports))
	return nil
}

// runnerNetwork detects (and unless checkOnly creates) the one runner
// network all profiles share, and parses network.allow against its subnet.
func runnerNetwork(ctx context.Context, dk *dockerbackend.Docker, res *config.Resolved, checkOnly bool) (netfw.Host, []netfw.Allow, error) {
	nets := networks(res)
	if len(nets) != 1 {
		// one bridge, one firewall: the chains are shared by name
		return netfw.Host{}, nil, fmt.Errorf("firewall: all profiles must use the same runner.network (have %s)", strings.Join(nets, ","))
	}
	in, err := dk.GatherNetwork(ctx, nets[0])
	if err != nil {
		return netfw.Host{}, nil, err
	}
	h, err := netfw.Detect(in)
	if err != nil {
		return netfw.Host{}, nil, fmt.Errorf("firewall: %w", err)
	}
	allow, err := netfw.ParseAllowList(res.Network.Allow, h.Subnet)
	if err != nil {
		return netfw.Host{}, nil, err
	}
	if h.Exists {
		return h, allow, nil
	}
	if checkOnly {
		return netfw.Host{}, nil, fmt.Errorf("network %s does not exist (it is created on the first real start)", h.Network)
	}
	if err := dk.CreateNetwork(ctx, h); err != nil {
		return netfw.Host{}, nil, fmt.Errorf("create network %s: %w", h.Network, err)
	}
	return h, allow, nil
}

// profileSlices maps profile ID -> slice, or nil when no limits are set
// anywhere (runners then stay in Docker's default cgroup, as before).
func profileSlices(res *config.Resolved) map[string]string {
	if !limitsUsed(res) {
		return nil
	}
	out := map[string]string{}
	for _, p := range res.Profiles {
		out[p.ID] = slices.ProfileSlice(p.ID)
	}
	return out
}

// limitsUsed: runners need their own slices when limits.* are set, or when
// any runner has a min (rfc GHA-011: memory.low only protects inside a
// protected parent; cpu.weight of all runners vs system.slice).
func limitsUsed(res *config.Resolved) bool {
	if res.Limits.CPUs > 0 || res.Limits.MemoryMB > 0 {
		return true
	}
	for _, p := range res.Profiles {
		if p.Config.Limits.CPUs > 0 || p.Config.Limits.MemoryMB > 0 || p.Config.Run.Resources.Guaranteed() {
			return true
		}
	}
	return false
}

// slicesProtection: the root slice's memory.low = allocatable memory and
// cpu.weight = 100 x allocatable/reserved CPUs (vs system.slice at 100),
// profile slices pass protection down (MemoryLow=infinity). Zero when no
// profile has a min (slices exactly as before).
func slicesProtection(res *config.Resolved, alloc scaler.Capacity) (rootLowMB, rootWeight, profileLowMB int64) {
	guaranteed := false
	for _, p := range res.Profiles {
		guaranteed = guaranteed || p.Config.Run.Resources.Guaranteed()
	}
	if !guaranteed {
		return 0, 0, 0
	}
	rootLowMB, profileLowMB = alloc.MemoryMB, -1
	if r := res.Host.Reserve.CPUs; r > 0 && alloc.CPUs > 0 {
		rootWeight = min(10000, max(1, int64(100*alloc.CPUs/r+0.5)))
	}
	return rootLowMB, rootWeight, profileLowMB
}

func setupSlices(res *config.Resolved, log *slog.Logger) (map[string]string, error) {
	if !limitsUsed(res) {
		return nil, nil
	}
	rootLow, rootWeight, profLow := slicesProtection(res, hostCapacity(res, log))
	pl := map[string]slices.Limits{}
	for _, p := range res.Profiles {
		pl[p.ID] = slices.Limits{CPUs: p.Config.Limits.CPUs, MemoryMB: p.Config.Limits.MemoryMB, MemoryLowMB: profLow}
	}
	sl, err := slices.Ensure(func(a ...string) error {
		out, err := exec.Command("systemctl", a...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("systemctl %s: %v: %s", strings.Join(a, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}, slices.Limits{CPUs: res.Limits.CPUs, MemoryMB: res.Limits.MemoryMB, MemoryLowMB: rootLow, CPUWeight: rootWeight}, pl)
	if err != nil {
		return nil, fmt.Errorf("runner slices: %w", err)
	}
	log.Info("runner slices", "root", slices.Root, "cpus", res.Limits.CPUs, "memoryMB", res.Limits.MemoryMB,
		"memoryLowMB", rootLow, "cpuWeight", rootWeight)
	return sl, nil
}

// diskRoot holds per-runner disk images (runner.resources.max.diskMB), in
// the daemon's state dir. diskRoots also lists the 0.2x location: runners
// started before an upgrade keep their (mounted) images there until removed
// (rfc RBX-001).
func diskRoot() string { return filepath.Join(stateDirOr("/var/lib/runbox"), "disks") }

func diskRoots() []string {
	return dedupe([]string{diskRoot(), "/var/lib/runbox/disks", "/var/lib/gha-scaleset/disks"})
}

// stateDirOr: stateDir, or def when there is none.
func stateDirOr(def string) string {
	if d := stateDir(); d != "" {
		return d
	}
	return def
}

// setupDirs creates what the dropped daemon writes to and hands it over.
func setupDirs(res *config.Resolved) error {
	if res.User == "" {
		return nil
	}
	uid, gid, _, err := privdrop.Target(res.User)
	if err != nil {
		return err
	}
	sd := stateDirOr("/var/lib/runbox")
	for _, d := range append([]string{stageDir(), sd, diskRoot()}, clonePoolDirs(res)...) {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
		if err := os.Chown(d, int(uid), int(gid)); err != nil {
			return err
		}
	}
	// state files written by an earlier root daemon (e.g. jobs-*.json)
	ents, _ := os.ReadDir(sd)
	for _, e := range ents {
		if !e.IsDir() {
			_ = os.Chown(filepath.Join(sd, e.Name()), int(uid), int(gid))
		}
	}
	return nil
}

// usesHostRuntime: some profile runs runtime host (its runners need root
// at every start: the privilege helper with user:).
func usesHostRuntime(res *config.Resolved) bool {
	for _, p := range res.Profiles {
		if p.Run.Runtime == hostrt.Name {
			return true
		}
	}
	return false
}

// needsVolumeCaps: per-job volumes (attach into running runners), shared
// volume staging (bind mounts) and per-runner disk images (loop mounts) are
// the only privileged operations after setup.
func needsVolumeCaps(res *config.Resolved) bool {
	for _, p := range res.Profiles {
		if len(jobVolumes(p.Config)) > 0 || p.Config.Run.Resources.Max.DiskMB > 0 || len(p.Config.Volumes.Clones()) > 0 {
			return true
		}
		if v := p.Config.Volumes; v.Shared().HostPath != "" || len(v.Extra()) > 0 {
			return true
		}
	}
	return false
}

func capNames(caps []uintptr) string {
	var m uint64
	for _, c := range caps {
		m |= 1 << c
	}
	if n := privdrop.Names(m); len(n) > 0 {
		return strings.Join(n, ",")
	}
	return "none"
}

// logCaps reports the effective capabilities of the running daemon.
func logCaps(log *slog.Logger) {
	if !privdrop.IsChild() {
		return
	}
	m, err := privdrop.Current()
	if err != nil {
		return
	}
	b, _ := privdrop.Bounding()
	log.Info("running unprivileged", "uid", os.Getuid(), "gid", os.Getgid(), "caps", strings.Join(privdrop.Names(m), ","),
		"bounding", strings.Join(privdrop.Names(b), ","))
}

// runnerDisk implements scaler.RunnerDisk with diskimg (runner.resources.max.diskMB).
type runnerDisk struct {
	sizeMB int64
	x      diskimg.Exec
}

func (d runnerDisk) img(name string) diskimg.Image {
	dir := hostpaths.Host.FindDisk(diskRoots(), name)
	return diskimg.Image{File: filepath.Join(dir, name+".img"), Mount: filepath.Join(dir, name), SizeMB: d.sizeMB}
}

func (d runnerDisk) Prepare(name string) (string, string, error) {
	im := d.img(name)
	if _, err := diskimg.Ensure(d.x, im); err != nil {
		return "", "", err
	}
	dd, wd := filepath.Join(im.Mount, "docker"), filepath.Join(im.Mount, "work")
	if err := os.MkdirAll(dd, 0o710); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(wd, 0o755); err != nil {
		return "", "", err
	}
	// the runner user (uid 1001 in the image) owns its work dir; with Sysbox's
	// ID-mapped mounts host uid 1001 appears as 1001 inside
	if err := os.Chown(wd, 1001, 1001); err != nil {
		return "", "", err
	}
	return dd, wd, nil
}

func (d runnerDisk) Release(name string) error { return diskimg.Remove(d.x, d.img(name)) }

// ioDeviceOf is ioDevice; a variable only so tests can see which path's
// disk runnerSpec looks up without touching the host's /var/lib.
var ioDeviceOf = ioDevice

// ioDevice returns "major:minor" of the whole disk holding path (cgroup
// io.max works on whole devices, not partitions).
func ioDevice(path string) (string, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return "", err
	}
	maj, min := unix.Major(uint64(st.Dev)), unix.Minor(uint64(st.Dev))
	// partition -> parent disk via sysfs
	link, err := os.Readlink(fmt.Sprintf("/sys/dev/block/%d:%d", maj, min))
	if err == nil {
		if _, err := os.Stat(filepath.Join("/sys/dev/block", fmt.Sprintf("%d:%d", maj, min), "partition")); err == nil {
			parent := filepath.Base(filepath.Dir(link))
			if b, err := os.ReadFile(filepath.Join("/sys/class/block", parent, "dev")); err == nil {
				return strings.TrimSpace(string(b)), nil
			}
		}
	}
	return fmt.Sprintf("%d:%d", maj, min), nil
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// unreachableFor returns the first directory/file on path the user can't
// traverse/execute ("" = fine). Checks "other" and group bits only (the user
// is a system account, never the owner of a release directory).
func unreachableFor(path, user string) string {
	uid, gid, groups, err := privdrop.Target(user)
	if err != nil {
		return ""
	}
	who := accessor{uid: uid, groups: map[uint32]bool{gid: true}}
	for _, g := range groups {
		who.groups[g] = true
	}
	var chain []string
	for d := filepath.Dir(path); ; d = filepath.Dir(d) {
		chain = append([]string{d}, chain...)
		if d == "/" {
			break
		}
	}
	for _, d := range append(chain, path) {
		if !who.may(d, 1) {
			return d
		}
	}
	return ""
}

// accessor is a user (uid + groups) checking file permissions.
type accessor struct {
	uid    uint32
	groups map[uint32]bool
}

// may: the user has permission bit (1 = x, 2 = w, 4 = r) on p, by owner,
// group or other bits.
func (a accessor) may(p string, bit os.FileMode) bool {
	st, err := os.Stat(p)
	if err != nil {
		return false
	}
	sys, _ := st.Sys().(*syscall.Stat_t)
	m := st.Mode().Perm()
	switch {
	case sys != nil && sys.Uid == a.uid:
		return m&(bit<<6) != 0
	case sys != nil && a.groups[sys.Gid]:
		return m&(bit<<3) != 0
	default:
		return m&bit != 0
	}
}

// checkRunnerEndpoints refuses addresses runners are told to use but could
// never reach: registryCache.listen must be the runner network's bridge IP
// (the only host address the firewall opens), and a registryMirror on a
// private address must be the bridge IP or covered by network.allow.
// Typical cause: the config was copied from another host whose runner
// network has a different subnet. Without this, every pull would wait for
// the unreachable mirror first.
func checkRunnerEndpoints(res *config.Resolved, h netfw.Host, allow []netfw.Allow) error {
	gw := h.Gateway.String()
	if res.RegistryCache.Enabled {
		if host, _, err := net.SplitHostPort(res.RegistryCache.Listen); err == nil && host != gw {
			return fmt.Errorf("registryCache.listen %s: runners on %s (%s) can only reach the cache on the bridge IP %s; set registryCache.listen: %s:<port> (the config may come from a host with another runner subnet)",
				res.RegistryCache.Listen, h.Network, h.Subnet, gw, gw)
		}
	}
	if res.DNS.Enabled && anyForwarder(res) {
		if host, _, err := net.SplitHostPort(res.DNS.Listen); err == nil && host != gw {
			return fmt.Errorf("dns.listen %s: runners on %s (%s) can only reach the DNS forwarder on the bridge IP %s; set dns.listen: %s:53 (or runner.dns.use: host)",
				res.DNS.Listen, h.Network, h.Subnet, gw, gw)
		}
	}
	for _, p := range res.Profiles {
		if m := p.Config.Run.RegistryMirror; !mirrorReachable(m, gw, allow) {
			return fmt.Errorf("profile %s: runner.registryMirror %s is a private address runners can't reach (firewall); use the bridge IP %s, add it to network.allow, or drop it (registry cache: registryCache + runner.registries)",
				p.ID, m, gw)
		}
	}
	return nil
}

// mirrorReachable: no mirror, a public one, the bridge IP (opened), or a
// private address covered by network.allow.
func mirrorReachable(mirror, gw string, allow []netfw.Allow) bool {
	if mirror == "" {
		return true
	}
	u, err := url.Parse(mirror)
	if err != nil || u.Hostname() == "" {
		return true
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || !blockedAddr(ip) || u.Hostname() == gw {
		return true
	}
	for _, a := range allow {
		if a.Prefix.Contains(ip) {
			return true
		}
	}
	return false
}

func blockedAddr(ip netip.Addr) bool {
	for _, b := range netfw.Blocked {
		if netip.MustParsePrefix(b).Contains(ip) {
			return true
		}
	}
	return false
}
