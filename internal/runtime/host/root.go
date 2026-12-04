package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/runtime/host/sandbox"
)

// Root is everything a host runner needs root for (rfc GHA-026 §4). The
// backend asks for it by runner name and image id only; the implementation
// builds every path itself under Dir. Two implementations: Local (the
// daemon is root) and the privilege helper's client (the daemon dropped to
// `user:`; the root parent runs Local on its behalf).
type Root interface {
	RootFS
	RootUnits
	ReadFile(runner, path string) ([]byte, error)
	NetPid(runner string) (int, error)
}

// RootFS: images and runner roots.
type RootFS interface {
	HasImage(id string) bool
	// UnpackImage reads a docker export tar from r into rootfs/<id>.
	UnpackImage(id string, r io.Reader) error
	// MakeDirs creates the runner's directory tree (before its holder
	// container, which binds the runner's Docker data dir).
	MakeDirs(runner string) error
	PrepareRoot(p Prepare) error
	CleanupRoot(runner string) error
	StickyReset(key string) error
}

// RootUnits: runner units.
type RootUnits interface {
	StartUnit(u UnitRequest) error
	StopUnit(unit string) error
	UnitActive(unit string) bool
}

// Prepare is one runner's root: overlay on rootfs/<ImageID>, files inside.
type Prepare struct {
	Runner, ImageID, Holder string
	Sticky                  string // key: start from / keep into sticky/<key> (rfc GHA-026)
	ResolvConf, Hostname    string
	Spec                    sandbox.Spec // Root and bind sources are checked by Local; Userns is set by Local
}

// UnitRequest starts a runner's unit.
type UnitRequest struct {
	Runner, Unit, Slice string
	NetPid              int
	Limits              runtime.ResourceLimits
}

// Local is Root in this process (needs root). Also what the privilege
// helper runs for an unprivileged daemon.
type Local struct {
	Sys  Sys
	Self string // this binary (the sandbox helper of every runner)
	// Allowed reports whether a host path may be bound into a runner (the
	// helper: the daemon's configured volumes and job slots); nil = any.
	Allowed func(path string) bool
	// Userns: runners run in a user namespace (runner.sandbox.host.userns,
	// from this process's own config; rfc GHA-026 §5).
	Userns bool
	mu     sync.Mutex
}

func (l *Local) runner(name string) layout { return layout{runnerDir(name)} }

// HasImage: rootfs/<id> is completely unpacked.
func (l *Local) HasImage(id string) bool {
	_, err := os.Stat(filepath.Join(Dir, "rootfs", id, ".complete"))
	return err == nil
}

// UnpackImage unpacks into rootfs/<id> (via .tmp) and prunes unused ones.
func (l *Local) UnpackImage(id string, r io.Reader) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.HasImage(id) {
		_, _ = io.Copy(io.Discard, r)
		return nil
	}
	dir := filepath.Join(Dir, "rootfs", id)
	if err := unpackFrom(r, dir); err != nil {
		return err
	}
	pruneRootfs(dir, keepRootfs)
	return nil
}

// MakeDirs creates the runner's directory tree.
func (l *Local) MakeDirs(runner string) error { return prepareDirs(l.runner(runner)) }

// PrepareRoot mounts the runner's overlay root (dirs from MakeDirs) and
// writes the files the sandbox needs.
func (l *Local) PrepareRoot(p Prepare) error {
	ly := l.runner(p.Runner)
	lower := filepath.Join(Dir, "rootfs", p.ImageID)
	if !l.HasImage(p.ImageID) {
		return fmt.Errorf("image %s is not unpacked", p.ImageID)
	}
	if err := l.checkSpec(ly, p.Spec); err != nil {
		return err
	}
	if err := prepareDirs(ly); err != nil {
		return err
	}
	if p.Sticky != "" {
		if err := l.restoreSticky(ly, p.Sticky, p.ImageID); err != nil {
			return err
		}
	}
	if err := l.mountOrUserns(ly, &p, lower); err != nil {
		return err
	}
	b, _ := json.Marshal(p.Spec)
	// All 0600, root's: the spec carries the runner's registration (JIT)
	// config. A userns runner gets its spec from its parent over a pipe.
	for path, data := range map[string][]byte{
		filepath.Join(ly.dir, "holder"): []byte(p.Holder + "\n"), filepath.Join(ly.dir, "lower"): []byte(lower + "\n"),
		ly.spec(): b,
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// mountOrUserns: with a user namespace (decided here, by the root side's
// config, never by the request) the helper mounts the overlay over an
// ID-mapped lower when the runner starts; here the runner gets its range
// and its dirs the range's ownership. Without, the overlay is mounted here
// and the files written into it.
func (l *Local) mountOrUserns(ly layout, p *Prepare, lower string) error {
	if !l.Userns {
		p.Spec.Userns, p.Spec.Net, p.Spec.ResolvConf = nil, nil, ""
		if err := l.Sys.MountOverlay(lower, ly.upper(), ly.work(), ly.merged()); err != nil {
			return err
		}
		if p.ResolvConf != "" {
			_ = os.WriteFile(filepath.Join(ly.merged(), "etc", "resolv.conf"), []byte(p.ResolvConf), 0o644)
		}
		return os.WriteFile(filepath.Join(ly.merged(), "etc", "hostname"), []byte(p.Hostname+"\n"), 0o644)
	}
	return usernsPrepare(ly, p)
}

// usernsPrepare: claim the runner's range, chown its dirs to the range's
// base uid, and put resolv.conf into the spec (the child writes it into the
// overlay, which isn't mounted yet).
func usernsPrepare(ly layout, p *Prepare) error {
	if p.Spec.Net == nil || p.Spec.Net.If == "" {
		return errors.New("runner.sandbox.host.userns: the runner's network (holder interface, address, gateway) is unknown")
	}
	r, err := claimRange(p.Runner)
	if err != nil {
		return err
	}
	p.Spec.Userns = &sandbox.UsernsSpec{UIDBase: r.UIDBase, UIDSize: r.UIDSize}
	if os.Geteuid() == 0 { // tests run unprivileged: the chown is verified live
		for _, d := range []string{ly.upper(), ly.work(), ly.docker()} {
			if err := os.Chown(d, r.UIDBase, r.UIDBase); err != nil {
				return err
			}
		}
	}
	p.Spec.ResolvConf = p.ResolvConf
	return nil
}

// checkSpec: the spec's root is this runner's merged dir, its binds are
// the runner's own docker dir or allowed host paths, and it is a valid
// sandbox plan.
func (l *Local) checkSpec(ly layout, s sandbox.Spec) error {
	if s.Root != ly.merged() {
		return fmt.Errorf("sandbox root %q is not the runner's", s.Root)
	}
	for _, b := range s.Binds {
		if b.Source != ly.docker() && l.Allowed != nil && !l.Allowed(b.Source) {
			return fmt.Errorf("sandbox bind %s: not a configured volume or job slot", b.Source)
		}
	}
	_, err := sandbox.Plan(s)
	return err
}

// prepareDirs: Dir, runners/ and the runner's dir traversable only (their
// files are root's), the overlay root listable.
func prepareDirs(ly layout) error {
	for _, d := range []string{Dir, filepath.Dir(ly.dir), ly.dir} {
		if err := os.MkdirAll(d, 0o711); err != nil {
			return err
		}
		_ = os.Chmod(d, 0o711)
	}
	for d, mode := range map[string]os.FileMode{ly.upper(): 0o755, ly.work(): 0o700, ly.merged(): 0o755, ly.docker(): 0o710} {
		if err := os.MkdirAll(d, mode); err != nil {
			return err
		}
		if err := os.Chmod(d, mode); err != nil {
			return err
		}
	}
	return nil
}

// CleanupRoot unmounts and deletes the runner's directory (with a user
// namespace: also the ID-mapped lower the helper mounted).
func (l *Local) CleanupRoot(runner string) error {
	ly := l.runner(runner)
	if err := l.Sys.Unmount(ly.merged()); err != nil {
		return fmt.Errorf("unmount %s: %w", ly.merged(), err)
	}
	_ = l.Sys.Unmount(filepath.Join(ly.dir, "idlower"))
	if err := l.keepSticky(ly); err != nil {
		return err
	}
	if !strings.HasPrefix(ly.dir, filepath.Join(Dir, "runners")+"/") {
		return errors.New("refusing to delete " + ly.dir)
	}
	if err := os.RemoveAll(ly.dir); err != nil {
		return err
	}
	releaseRange(runner)
	return nil
}

// NetPid: the pid whose network namespace is the runner's, when it isn't
// the holder's (userns: the helper records its child; root-owned, outside
// the runner's root, so the job can't redirect the network metrics).
func (l *Local) NetPid(runner string) (int, error) {
	b, err := os.ReadFile(netpidFile(l.runner(runner).dir))
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		return 0, fmt.Errorf("netpid of %s: %q", runner, b)
	}
	return pid, nil
}

// netpidFile: in the runner's dir (root's, 0711), not in its root.
func netpidFile(runnerDir string) string { return filepath.Join(runnerDir, "netpid") }

// StartUnit starts the runner's unit with this binary as sandbox helper.
func (l *Local) StartUnit(u UnitRequest) error {
	_, err := l.Sys.StartUnit(Unit{Name: u.Unit, Slice: u.Slice, NetPid: u.NetPid,
		Argv: []string{l.Self, HelperArg, l.runner(u.Runner).spec()}, Limits: u.Limits})
	return err
}

// StopUnit stops a runner's unit.
func (l *Local) StopUnit(unit string) error { return l.Sys.StopUnit(unit) }

// UnitActive reports whether a runner's unit runs.
func (l *Local) UnitActive(unit string) bool { return l.Sys.UnitActive(unit) }

// ReadFile reads a file inside the runner's root (never outside it).
func (l *Local) ReadFile(runner, path string) ([]byte, error) {
	ly := l.runner(runner)
	return os.ReadFile(filepath.Join(ly.merged(), filepath.Clean("/"+path)))
}

var _ Root = (*Local)(nil)

// Sticky host runners (rfc GHA-026): the state of key k lives in
// sticky/<k>/{upper,docker} with the image id it was built on in
// sticky/<k>/base; a runner started for k takes them over (rename, so a
// state is never used by two runners) and gives them back on cleanup.

func stickyDir(key string) string { return filepath.Join(Dir, "sticky", key) }

// restoreSticky moves key's kept state into the runner (same image only;
// a state built on another image is dropped). Records the key.
func (l *Local) restoreSticky(ly layout, key, imageID string) error {
	if !stickyKeyRE.MatchString(key) {
		return fmt.Errorf("sticky key %q", key)
	}
	sd := stickyDir(key)
	if err := os.WriteFile(filepath.Join(ly.dir, "sticky"), []byte(key+"\n"+imageID+"\n"), 0o600); err != nil {
		return err
	}
	base, err := os.ReadFile(filepath.Join(sd, "base"))
	if err != nil {
		return nil // nothing kept yet
	}
	if strings.TrimSpace(string(base)) != imageID {
		return os.RemoveAll(sd) // built on another runner image: start over
	}
	for _, d := range []struct{ from, to string }{{filepath.Join(sd, "upper"), ly.upper()}, {filepath.Join(sd, "docker"), ly.docker()}} {
		if _, err := os.Stat(d.from); err != nil {
			continue
		}
		if err := os.RemoveAll(d.to); err != nil {
			return err
		}
		if err := os.Rename(d.from, d.to); err != nil {
			return fmt.Errorf("restore sticky state: %w", err)
		}
	}
	return nil
}

// keepSticky moves a sticky runner's upper and docker dirs back to its key
// (after the overlay is unmounted).
func (l *Local) keepSticky(ly layout) error {
	b, err := os.ReadFile(filepath.Join(ly.dir, "sticky"))
	if err != nil {
		return nil // not sticky
	}
	f := strings.Fields(string(b))
	if len(f) != 2 || !stickyKeyRE.MatchString(f[0]) {
		return nil
	}
	sd := stickyDir(f[0])
	if err := os.MkdirAll(sd, 0o700); err != nil {
		return err
	}
	for _, d := range []struct{ from, to string }{{ly.upper(), filepath.Join(sd, "upper")}, {ly.docker(), filepath.Join(sd, "docker")}} {
		_ = os.RemoveAll(d.to)
		if err := os.Rename(d.from, d.to); err != nil {
			return fmt.Errorf("keep sticky state: %w", err)
		}
	}
	return os.WriteFile(filepath.Join(sd, "base"), []byte(f[1]+"\n"), 0o600)
}

// StickyReset drops key's kept state.
func (l *Local) StickyReset(key string) error {
	if !stickyKeyRE.MatchString(key) {
		return fmt.Errorf("sticky key %q", key)
	}
	return os.RemoveAll(stickyDir(key))
}

// stickyKeyRE: a key as stored (owner key with "/" -> "_").
var stickyKeyRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,99}$`)

// StickyKey maps an owner key ("p/ci") to a directory name.
func StickyKey(key string) string { return strings.ToLower(strings.ReplaceAll(key, "/", "_")) }
