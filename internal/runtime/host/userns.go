// rfc GHA-026 phase 5: a host runner in its own user namespace.
//
// The runner's root (uid 0) is mapped to an unprivileged host range; its
// capabilities count only for things its namespaces own (its mounts, its
// network, its pids, its cgroup subtree). Host-wide files (/proc/sys, /sys,
// sysrq) stay unwritable because their owner (host root) is not mapped.
// A job that wants to escape has no host uid to escape to.
//
// The ranges are a fixed block: UsernsSlots ranges of UsernsSize ids from
// UsernsBase, reserved for UsernsOwner in /etc/subuid and /etc/subgid
// (deploy/install.sh; checked by the preflight), so useradd and other tools
// (Sysbox, rootless Docker) never hand them out. The block lies in what
// systemd documents as unused (0x70000000-0x7FFDFFFF; below 2^31, so no
// signedness trouble). Only the root side (Local: the root daemon, or the
// privilege helper of a `user:` daemon) allocates ranges: a runner claims a
// slot with an O_EXCL file under Dir/userns (atomic across profiles,
// survives daemon restarts); CleanupRoot releases it.

package host

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// The user namespace block (rfc GHA-026 §5).
const (
	UsernsOwner = "runbox-host-runners" // /etc/subuid owner of the reserved block
	UsernsBase  = 0x70000000            // 1879048192
	UsernsSize  = 65536                 // ids per runner
	UsernsSlots = 64                    // concurrent host runners with userns
)

// legacyUsernsOwner: the owner name hosts set up by 0.2x use (rfc RBX-001).
const legacyUsernsOwner = "gha-host-runners"

// SubuidLine is the /etc/subuid and /etc/subgid entry reserving the block.
func SubuidLine() string { return subuidLineFor(UsernsOwner) }

func subuidLineFor(owner string) string {
	return fmt.Sprintf("%s:%d:%d", owner, UsernsBase, UsernsSize*UsernsSlots)
}

// Userns: whether host runners run in a user namespace.
type Userns struct {
	Enabled bool
}

// Range is one runner's uid/gid range.
type Range struct {
	UIDBase int // first host uid this runner maps
	UIDSize int
}

// subuidDir is where subuid/subgid live; a variable so tests can point it
// at a temp dir.
var subuidDir = "/etc"

// CheckSubuid: /etc/subuid and /etc/subgid both reserve the block for
// UsernsOwner and no other entry overlaps it.
func CheckSubuid() error { return checkSubuidIn(subuidDir) }

func checkSubuidIn(dir string) error {
	for _, f := range []string{"subuid", "subgid"} {
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			return fmt.Errorf("runner.sandbox.host.userns: %w (deploy/install.sh reserves the runners' ids)", err)
		}
		if err := checkSubidFile(f, string(b)); err != nil {
			return err
		}
	}
	return nil
}

// checkSubidFile checks one subuid/subgid file's content.
func checkSubidFile(name, content string) error {
	lo, hi := UsernsBase, UsernsBase+UsernsSize*UsernsSlots
	found := false
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == SubuidLine() || line == subuidLineFor(legacyUsernsOwner) {
			found = true
			continue
		}
		p := strings.Split(line, ":")
		if len(p) != 3 {
			continue
		}
		start, err1 := strconv.Atoi(p[1])
		size, err2 := strconv.Atoi(p[2])
		if err1 == nil && err2 == nil && start < hi && start+size > lo {
			return fmt.Errorf("runner.sandbox.host.userns: /etc/%s entry %q overlaps the runners' ids %d-%d", name, line, lo, hi-1)
		}
	}
	if !found {
		return fmt.Errorf("runner.sandbox.host.userns: /etc/%s lacks %q (deploy/install.sh adds it)", name, SubuidLine())
	}
	return nil
}

// slotsDir holds one claim file per range in use (content: the runner).
func slotsDir() string { return filepath.Join(Dir, "userns") }

func slotFile(i int) string { return filepath.Join(slotsDir(), strconv.Itoa(i)) }

func rangeOf(i int) Range { return Range{UIDBase: UsernsBase + i*UsernsSize, UIDSize: UsernsSize} }

// claimRange gives runner its range: the one it already holds (the same
// runner prepared again), else the first free slot, claimed with an O_EXCL
// file (two runners, even of different profiles, never share a range). A
// claim whose runner directory is gone (removed without CleanupRoot) is
// stale and taken over.
func claimRange(runner string) (Range, error) {
	if err := os.MkdirAll(slotsDir(), 0o700); err != nil {
		return Range{}, err
	}
	unlock, err := lockSlots()
	if err != nil {
		return Range{}, err
	}
	defer unlock()
	if i, ok := slotOf(runner); ok {
		return rangeOf(i), nil
	}
	for i := 0; i < UsernsSlots; i++ {
		ok, err := claimSlot(i, runner)
		if err != nil {
			return Range{}, err
		}
		if ok {
			return rangeOf(i), nil
		}
	}
	return Range{}, fmt.Errorf("runner.sandbox.host.userns: all %d ranges in use", UsernsSlots)
}

// lockSlots: claims are serialized (flock: across goroutines and processes),
// so a claim is never seen half-written and a stale one is taken over once.
func lockSlots() (func(), error) {
	f, err := os.OpenFile(filepath.Join(slotsDir(), ".lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

// claimSlot claims slot i for runner (false: taken by a live runner).
// Called under lockSlots.
func claimSlot(i int, runner string) (bool, error) {
	if _, err := os.Stat(slotFile(i)); err == nil {
		if !staleSlot(i) {
			return false, nil
		}
		_ = os.Remove(slotFile(i))
	}
	f, err := os.OpenFile(slotFile(i), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, err
	}
	_, werr := f.WriteString(runner + "\n")
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(slotFile(i))
		return false, werr
	}
	return true, nil
}

// staleSlot: slot i's runner directory is gone.
func staleSlot(i int) bool {
	b, err := os.ReadFile(slotFile(i))
	if err != nil {
		return false
	}
	name := strings.TrimSpace(string(b))
	if name == "" {
		return true
	}
	_, err = os.Stat(runnerDir(name))
	return errors.Is(err, os.ErrNotExist)
}

// slotOf: the slot runner holds, if any.
func slotOf(runner string) (int, bool) {
	for i := 0; i < UsernsSlots; i++ {
		if b, err := os.ReadFile(slotFile(i)); err == nil && strings.TrimSpace(string(b)) == runner {
			return i, true
		}
	}
	return 0, false
}

// releaseRange frees runner's slot (if it holds one).
func releaseRange(runner string) {
	unlock, err := lockSlots()
	if err != nil {
		return // no slots dir: nothing claimed
	}
	defer unlock()
	if i, ok := slotOf(runner); ok {
		_ = os.Remove(slotFile(i))
	}
}
