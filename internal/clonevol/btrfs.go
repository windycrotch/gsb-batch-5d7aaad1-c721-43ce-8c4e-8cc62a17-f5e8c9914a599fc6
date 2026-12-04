package clonevol

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Exec runs a command and returns its combined output (a variable seam for
// tests, like internal/diskimg).
type Exec func(name string, args ...string) (string, error)

// System runs commands for real.
func System(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// Btrfs is the btrfs backend: subvolumes, snapshots, qgroup limits on
// exclusive bytes (rfc GHA-032 spike: works under Sysbox, no ID-shifting
// rewrite, EDQUOT inside the runner).
type Btrfs struct {
	X Exec
}

// btrfsMagic is the btrfs superblock magic (statfs f_type).
const btrfsMagic = 0x9123683E

// Name of this backend in config.
func (Btrfs) Name() string { return "btrfs" }

// Check: dir must be on btrfs, with quotas enabled (enabled here if not).
func (b Btrfs) Check(dir string) error {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return err
	}
	if uint32(st.Type) != btrfsMagic {
		return fmt.Errorf("%s is not on a btrfs filesystem (create one, e.g. mkfs.btrfs on a dedicated disk or partition, and mount it there)", dir)
	}
	if _, err := b.X("btrfs", "qgroup", "show", dir); err != nil {
		if _, err := b.X("btrfs", "quota", "enable", "--simple", dir); err != nil {
			if _, err := b.X("btrfs", "quota", "enable", dir); err != nil {
				return fmt.Errorf("enable btrfs quotas on %s: %w", dir, err)
			}
		}
	}
	return nil
}

// Snapshot: src "" creates an empty subvolume.
func (b Btrfs) Snapshot(src, dst string, readOnly bool) error {
	var err error
	switch {
	case src == "":
		_, err = b.X("btrfs", "subvolume", "create", dst)
		if err == nil && readOnly {
			_, err = b.X("btrfs", "property", "set", dst, "ro", "true")
		}
	case readOnly:
		_, err = b.X("btrfs", "subvolume", "snapshot", "-r", src, dst)
	default:
		_, err = b.X("btrfs", "subvolume", "snapshot", src, dst)
	}
	return err
}

// Delete removes a subvolume, read-only or not.
func (b Btrfs) Delete(path string) error {
	_, err := b.X("btrfs", "subvolume", "delete", path)
	if err != nil && strings.Contains(err.Error(), "No such file") {
		return nil
	}
	return err
}

// qgroup returns the "0/<id>" qgroup of a subvolume.
func (b Btrfs) qgroup(path string) (string, error) {
	out, err := b.X("btrfs", "subvolume", "show", path)
	if err != nil {
		return "", err
	}
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) == 3 && f[0] == "Subvolume" && f[1] == "ID:" {
			return "0/" + f[2], nil
		}
	}
	return "", fmt.Errorf("no subvolume ID for %s", path)
}

// sizes returns {referenced, exclusive} bytes of path's qgroup (with simple
// quotas: what the subvolume itself wrote).
func (b Btrfs) sizes(path string) (int64, int64, error) {
	qg, err := b.qgroup(path)
	if err != nil {
		return 0, 0, err
	}
	out, err := b.X("btrfs", "qgroup", "show", "--raw", path)
	if err != nil {
		return 0, 0, err
	}
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) >= 3 && f[0] == qg {
			r, err1 := strconv.ParseInt(f[1], 10, 64)
			e, err2 := strconv.ParseInt(f[2], 10, 64)
			if err1 != nil || err2 != nil {
				return 0, 0, fmt.Errorf("qgroup %s: unparsable %q", qg, l)
			}
			return r, e, nil
		}
	}
	return 0, 0, errors.New("qgroup " + qg + " not found (quotas disabled?)")
}

// Total: bytes the subvolume references, shared extents included. Simple
// quotas count only what a subvolume wrote itself (a snapshot's shared base
// reads as ~0), so this walks the tree with `btrfs filesystem du` (QUESTIONS
// Q10). Callers cache it; it is not for per-scrape use on large trees.
func (b Btrfs) Total(path string) (int64, error) {
	out, err := b.X("btrfs", "filesystem", "du", "-s", "--raw", path)
	if err != nil {
		return 0, err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	f := strings.Fields(lines[len(lines)-1])
	if len(f) < 1 {
		return 0, fmt.Errorf("btrfs filesystem du %s: unparsable %q", path, out)
	}
	return strconv.ParseInt(f[0], 10, 64)
}

// Exclusive: bytes only this subvolume holds.
func (b Btrfs) Exclusive(path string) (int64, error) {
	_, e, err := b.sizes(path)
	return e, err
}

// Limit caps the subvolume's exclusive bytes ("none" for 0).
func (b Btrfs) Limit(path string, bytes int64) error {
	qg, err := b.qgroup(path)
	if err != nil {
		return err
	}
	v := "none"
	if bytes > 0 {
		v = strconv.FormatInt(bytes, 10)
	}
	_, err = b.X("btrfs", "qgroup", "limit", "-e", v, qg, path)
	return err
}

// Free: bytes available on the filesystem holding dir.
func (Btrfs) Free(dir string) (int64, error) {
	_, free, err := StatFS(dir)
	return free, err
}
