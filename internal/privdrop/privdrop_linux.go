//go:build linux

// Package privdrop runs the daemon as an unprivileged user after its root
// setup phase (rfc GHA-009).
//
// Go can't reliably change the uid of a running multi-threaded process, so the
// root process re-executes itself as the configured user with exactly the
// capabilities the running daemon still needs as *ambient* capabilities
// (inherited across exec, nothing else), then waits for it and forwards
// signals. The child knows it is the dropped child from an env marker.
//
// Capabilities kept (measured on bbb-invoices with cmd/volprobe, 2026-11-06):
//   - CAP_SYS_ADMIN   staging bind mounts, open_tree/mount_setattr/move_mount
//     (per-job volume attach)
//   - CAP_SYS_PTRACE  open /proc/<runner pid>/ns/user for ID-mapped mounts
//   - CAP_DAC_OVERRIDE, CAP_CHOWN  per-job volume dirs owned by runner uid 1001
//
// Without per-job volumes nothing needs a capability: the set is empty.
package privdrop

import (
	"errors"
	"fmt"
	"github.com/bigbadbyte/runbox/internal/brand"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// EnvChild marks the re-executed, unprivileged child.
const EnvChild = brand.EnvPrefix + "DROPPED"

// Caps the daemon keeps when it manages per-job volumes.
var VolumeCaps = []uintptr{unix.CAP_SYS_ADMIN, unix.CAP_SYS_PTRACE, unix.CAP_DAC_OVERRIDE, unix.CAP_CHOWN}

// CloneCaps: VolumeCaps plus CAP_FOWNER, for cloned volumes (rfc GHA-032):
// btrfs snapshots a subvolume only for its owner or with CAP_FOWNER
// (inode_owner_or_capable in btrfs_mksnapshot), and a runner's dockerd
// leaves its clone owned by root.
var CloneCaps = append(append([]uintptr{}, VolumeCaps...), unix.CAP_FOWNER)

// Test seams. These exist only so tests can observe what Exec and lockDown
// would do without being root; production code never reassigns them and they
// default to the real calls.
var (
	// geteuid is os.Geteuid (tests: pretend to be root).
	geteuid = os.Geteuid
	// executable is os.Executable (tests: simulate a lookup failure).
	executable = os.Executable
	// allThreadsSyscall is syscall.AllThreadsSyscall (tests: record the
	// prctl calls instead of locking down the test process).
	allThreadsSyscall = syscall.AllThreadsSyscall
	// startChild is (*exec.Cmd).Start (tests: inspect the command instead
	// of starting it with dropped credentials).
	startChild = (*exec.Cmd).Start
)

// IsChild reports whether this process is the dropped child.
func IsChild() bool { return os.Getenv(EnvChild) == "1" }

// Target resolves a user name (or uid) to uid, primary gid and supplementary
// groups (incl. the docker group if the user is in it).
func Target(name string) (uid, gid uint32, groups []uint32, err error) {
	u, err := user.Lookup(name)
	if err != nil {
		if _, e2 := strconv.Atoi(name); e2 == nil {
			u, err = user.LookupId(name)
		}
		if err != nil {
			return 0, 0, nil, fmt.Errorf("user %q: %w", name, err)
		}
	}
	u64, _ := strconv.ParseUint(u.Uid, 10, 32)
	g64, _ := strconv.ParseUint(u.Gid, 10, 32)
	gids, _ := u.GroupIds()
	for _, g := range gids {
		if n, err := strconv.ParseUint(g, 10, 32); err == nil {
			groups = append(groups, uint32(n))
		}
	}
	return uint32(u64), uint32(g64), groups, nil
}

// Exec re-runs the current binary with the same arguments as the given user,
// keeping only caps (ambient). It blocks until the child exits, forwarding
// SIGTERM/SIGINT/SIGHUP, and returns the child's exit code.
func Exec(name string, caps []uintptr, extraEnv ...string) (int, error) {
	return ExecServe(name, caps, nil, extraEnv...)
}

// EnvKeepCaps tells the child which capabilities to keep when it locks
// itself down (ExecServe: the parent stays root).
const EnvKeepCaps = brand.EnvPrefix + "KEEP_CAPS"

// ExecServe is Exec with privilege separation (rfc GHA-026 §4): with serve
// set, the root parent keeps its privileges and, after starting the child,
// runs serve with its end of a socket pair whose other end is the child's
// fd 3. The child locks itself down at start (LockDownChild). serve's
// return (the child closed its end) or the child's exit ends both.
func ExecServe(name string, caps []uintptr, serve func(parent *os.File) error, extraEnv ...string) (int, error) {
	return ExecWith(name, caps, serve, nil, extraEnv...)
}

// ExecWith is ExecServe plus onStart, called (in its own goroutine) with
// a function signalling the child once it runs; the parent's config
// watcher uses it (rfc GHA-029 §5). It stops being called when the child
// exits.
func ExecWith(name string, caps []uintptr, serve func(parent *os.File) error, onStart func(signal func(os.Signal) error), extraEnv ...string) (int, error) {
	cmd, err := childCommand(name, caps, serve != nil, extraEnv)
	if err != nil {
		return 0, err
	}
	var parentEnd *os.File
	if serve != nil {
		p, c, err := socketPair()
		if err != nil {
			return 0, err
		}
		parentEnd = p
		cmd.ExtraFiles = []*os.File{c} // fd 3 in the child
		defer c.Close()
	} else if err := lockDown(caps); err != nil {
		// No helper: harden what the child inherits right here (the parent
		// only waits from now on): bounding set and no_new_privs.
		return 0, err
	}
	if err := startChild(cmd); err != nil {
		return 0, fmt.Errorf("start as %s: %w", name, err)
	}
	if parentEnd != nil {
		cmd.ExtraFiles[0].Close() // only the child holds its end now
		go serveChild(cmd, parentEnd, serve)
	}
	if onStart != nil {
		go onStart(cmd.Process.Signal)
	}
	return waitChild(cmd, onStart == nil)
}

// childCommand: this binary again, as user name, with the kept caps
// ambient (plus setpcap for the child's own lock-down when the parent
// serves) and Pdeathsig.
func childCommand(name string, caps []uintptr, serving bool, extraEnv []string) (*exec.Cmd, error) {
	if geteuid() != 0 {
		return nil, errors.New("privilege drop needs to start as root")
	}
	uid, gid, groups, err := Target(name)
	if err != nil {
		return nil, err
	}
	if uid == 0 {
		return nil, errors.New("user: refusing to \"drop\" to root")
	}
	self, err := executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(self, os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(append(os.Environ(), EnvChild+"=1"), extraEnv...)
	ambient := caps
	if serving { // the child locks itself down (the parent stays root)
		cmd.Env = append(cmd.Env, EnvKeepCaps+"="+capList(caps))
		ambient = append(append([]uintptr{}, caps...), unix.CAP_SETPCAP) // for LockDownChild only
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential:  &syscall.Credential{Uid: uid, Gid: gid, Groups: groups},
		AmbientCaps: ambient,
	}
	if serving {
		cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL // the helper gone: the daemon goes too
	}
	return cmd, nil
}

// serveChild runs the helper until the child closes its end, then stops it.
func serveChild(cmd *exec.Cmd, parentEnd *os.File, serve func(*os.File) error) {
	err := serve(parentEnd)
	parentEnd.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, "privilege helper:", err)
	}
	_ = cmd.Process.Signal(syscall.SIGTERM) // helper gone: the daemon can't work
}

// waitChild forwards SIGTERM/SIGINT (and SIGHUP if forwardHUP: without a
// config watcher in the parent, which handles SIGHUP itself) and returns
// the exit code.
func waitChild(cmd *exec.Cmd, forwardHUP bool) (int, error) {
	sig := make(chan os.Signal, 4)
	sigs := []os.Signal{syscall.SIGTERM, syscall.SIGINT}
	if forwardHUP {
		sigs = append(sigs, syscall.SIGHUP)
	}
	signal.Notify(sig, sigs...)
	go func() {
		for s := range sig {
			_ = cmd.Process.Signal(s)
		}
	}()
	err := cmd.Wait()
	signal.Stop(sig)
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

func lockDown(keep []uintptr) error {
	kept := map[uintptr]bool{}
	for _, c := range keep {
		kept[c] = true
	}
	for c := uintptr(0); c <= unix.CAP_LAST_CAP; c++ {
		if kept[c] {
			continue
		}
		if _, _, e := allThreadsSyscall(syscall.SYS_PRCTL, unix.PR_CAPBSET_DROP, c, 0); e != 0 && e != syscall.EINVAL {
			return fmt.Errorf("drop capability %d from the bounding set: %w", c, e)
		}
	}
	if _, _, e := allThreadsSyscall(syscall.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1, 0); e != 0 {
		return fmt.Errorf("set no_new_privs: %w", e)
	}
	return nil
}

// Bounding returns the bounding set of this process (tests, logs).
func Bounding() (uint64, error) {
	var m uint64
	for c := uintptr(0); c <= unix.CAP_LAST_CAP; c++ {
		r, err := unix.PrctlRetInt(unix.PR_CAPBSET_READ, c, 0, 0, 0)
		if err != nil {
			return 0, err
		}
		if r == 1 {
			m |= 1 << c
		}
	}
	return m, nil
}

// Current returns the effective capabilities of this process (for logs and tests).
func Current() (effective uint64, err error) {
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	if err := unix.Capget(&hdr, &data[0]); err != nil {
		return 0, err
	}
	return uint64(data[0].Effective) | uint64(data[1].Effective)<<32, nil
}

// Names renders a capability mask.
func Names(mask uint64) []string {
	names := map[uintptr]string{unix.CAP_SYS_ADMIN: "sys_admin", unix.CAP_SYS_PTRACE: "sys_ptrace",
		unix.CAP_DAC_OVERRIDE: "dac_override", unix.CAP_CHOWN: "chown", unix.CAP_FOWNER: "fowner",
		unix.CAP_NET_ADMIN: "net_admin", unix.CAP_SETUID: "setuid", unix.CAP_SETGID: "setgid"}
	var out []string
	for c := uintptr(0); c < 64; c++ {
		if mask&(1<<c) != 0 {
			if n, ok := names[c]; ok {
				out = append(out, n)
			} else {
				out = append(out, "cap"+strconv.Itoa(int(c)))
			}
		}
	}
	return out
}

// socketPair is privhelper.Pair without the import (privdrop stays a leaf).
var socketPair = func() (*os.File, *os.File, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	_ = unix.SetNonblock(fds[0], true) // parent's end: served via the runtime poller
	return os.NewFile(uintptr(fds[0]), "privhelper-parent"), os.NewFile(uintptr(fds[1]), "privhelper-child"), nil
}

// capList renders capability numbers ("21,19").
func capList(caps []uintptr) string {
	s := make([]string, len(caps))
	for i, c := range caps {
		s[i] = strconv.Itoa(int(c))
	}
	return strings.Join(s, ",")
}

// LockDownChild is the first thing a dropped child does when its parent
// stayed root (ExecServe; env EnvKeepCaps set): the parent couldn't lock
// down for it, so the child arrives with a full bounding set and, for this
// step only, CAP_SETPCAP. It drops every capability but the kept ones from
// its bounding set, then CAP_SETPCAP itself from all sets, then sets
// no_new_privs - all threads - leaving exactly what Exec's lockDown leaves.
// No-op for Exec's children and non-children.
func LockDownChild() error {
	v, ok := os.LookupEnv(EnvKeepCaps)
	if !ok || !IsChild() {
		return nil
	}
	_ = os.Unsetenv(EnvKeepCaps)
	keep := map[uintptr]bool{}
	for _, f := range strings.Split(v, ",") {
		if n, err := strconv.Atoi(f); err == nil {
			keep[uintptr(n)] = true
		}
	}
	if err := dropBounding(keep); err != nil {
		return err
	}
	if _, _, e := allThreadsSyscall(syscall.SYS_PRCTL, unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_LOWER, unix.CAP_SETPCAP); e != 0 && e != syscall.EINVAL {
		return fmt.Errorf("lower ambient setpcap: %w", e)
	}
	if err := capsetAllThreads(keep); err != nil {
		return err
	}
	if _, _, e := allThreadsSyscall(syscall.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1, 0); e != 0 {
		return fmt.Errorf("set no_new_privs: %w", e)
	}
	return nil
}

// dropBounding drops every capability not in keep from the bounding set.
func dropBounding(keep map[uintptr]bool) error {
	for c := uintptr(0); c <= unix.CAP_LAST_CAP; c++ {
		if keep[c] {
			continue
		}
		if _, _, e := allThreadsSyscall(syscall.SYS_PRCTL, unix.PR_CAPBSET_DROP, c, 0); e != 0 && e != syscall.EINVAL {
			return fmt.Errorf("drop capability %d from the bounding set: %w", c, e)
		}
	}
	return nil
}

// capsetAllThreads sets permitted = effective = inheritable = keep on
// every thread (capset is per thread).
func capsetAllThreads(keep map[uintptr]bool) error {
	var lo, hi uint32
	for c := range keep {
		if c < 32 {
			lo |= 1 << c
		} else {
			hi |= 1 << (c - 32)
		}
	}
	hdr := &unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	data := &[2]unix.CapUserData{{Effective: lo, Permitted: lo, Inheritable: lo}, {Effective: hi, Permitted: hi, Inheritable: hi}}
	if _, _, e := allThreadsSyscall(unix.SYS_CAPSET, uintptr(unsafe.Pointer(hdr)), uintptr(unsafe.Pointer(&data[0])), 0); e != 0 {
		return fmt.Errorf("capset: %w", e)
	}
	return nil
}
