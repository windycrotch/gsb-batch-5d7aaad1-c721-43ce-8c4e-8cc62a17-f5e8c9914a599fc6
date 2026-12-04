package clonevol

// ZFS backend (rfc GHA-032, QUESTIONS Q10). The pool directory (uri) is the
// mountpoint of a dataset (the "root" dataset); every slot and clone is a
// flat child dataset mounted at the matching path below it, so the pool
// logic (paths, renames) is the same as on btrfs:
//
//	<uri>/active, latest, previous  <root>/active, ...     readonly=on
//	<uri>/clones/<runner>           <root>/clones-<runner> clone of <base>@clone-<runner>, refquota
//	<uri>/stage/<runner>            <root>/stage-<runner>  clone of the runner's clone (prepare)
//
// Differences from btrfs, all found on a live pool (zfs 2.2):
//   - A zfs clone depends on its origin snapshot. A base is therefore never
//     a clone: Freeze copies the prepared stage with zfs send | receive,
//     so the runner's clone and the stage can go. A base replaced while
//     runners still use clones of it can't be destroyed: Delete renames it
//     to <root>/retired-* (unmounted) and later Deletes destroy it once its
//     last clone is gone.
//   - Unprivileged create/clone/receive exit 1 after creating the dataset
//     ("may only be mounted by root"); it is then mounted explicitly
//     (CAP_SYS_ADMIN, which the daemon keeps for a cloned volume).
//   - zfs leaves the empty mountpoint directory of a destroyed dataset.
//
// Sizes: "referenced" counts shared blocks, so Total is exact and cheap;
// "written" is a clone's own growth. Limit sets refquota, which caps
// referenced bytes (base + growth): the pool passes the full per-runner
// size (CapsReferenced).
//
// Permissions: zfs allow -u <daemon user> create,clone,destroy,snapshot,
// mount,promote,rename,send,receive,hold,readonly,mountpoint,canmount,
// refquota <root>.

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ZFS is the zfs backend.
type ZFS struct {
	X Exec
	// Pipe runs send | receive (nil: the real commands).
	Pipe func(send, recv []string) error
	// Now names retired bases (nil: time.Now).
	Now func() time.Time

	once    sync.Once
	rootErr error
	root    string // dataset mounted at the pool dir
	rootDir string
}

// Name of this backend in config.
func (*ZFS) Name() string { return "zfs" }

// CapsReferenced: Limit caps referenced bytes (base + growth), not growth.
func (*ZFS) CapsReferenced() bool { return true }

// Check: dir must be the mountpoint of a zfs dataset.
func (z *ZFS) Check(dir string) error {
	_, err := z.rootOf(dir)
	return err
}

func (z *ZFS) rootOf(dir string) (string, error) {
	z.once.Do(func() {
		out, err := z.X("zfs", "list", "-H", "-o", "name,mountpoint", "-t", "filesystem")
		if err != nil {
			z.rootErr = fmt.Errorf("zfs list: %w", err)
			return
		}
		want := filepath.Clean(dir)
		for _, l := range strings.Split(out, "\n") {
			f := strings.Split(l, "\t")
			if len(f) == 2 && filepath.Clean(f[1]) == want {
				z.root, z.rootDir = f[0], want
				return
			}
		}
		z.rootErr = fmt.Errorf("%s is not the mountpoint of a zfs dataset (create one: zfs create -o mountpoint=%s <pool>/gha-docker)", dir, dir)
	})
	return z.root, z.rootErr
}

// dataset maps a path under the pool dir to its dataset name: active ->
// <root>/active, clones/r1 -> <root>/clones-r1 (flat children; "clones"
// and "stage" stay plain directories of the root dataset). Check (at
// Open) must have found the root.
func (z *ZFS) dataset(path string) (string, error) {
	if z.root == "" {
		return "", errors.New("zfs pool not checked (Check first)")
	}
	rel, err := filepath.Rel(z.rootDir, filepath.Clean(path))
	if err != nil || strings.HasPrefix(rel, "..") || rel == "." {
		return "", fmt.Errorf("%s is not below the pool %s", path, z.rootDir)
	}
	// clones/<r> -> clones-<r>: flat children keep "clones" a plain dir
	return z.root + "/" + strings.ReplaceAll(rel, "/", "-"), nil
}

// Snapshot: src "" creates an empty dataset; otherwise a clone of a fresh
// snapshot of src. readOnly sets readonly=on.
func (z *ZFS) Snapshot(src, dst string, readOnly bool) error {
	ds, err := z.dataset(dst)
	if err != nil {
		return err
	}
	ro := "readonly=off"
	if readOnly {
		ro = "readonly=on"
	}
	if src == "" {
		_, err = z.X("zfs", "create", "-o", "mountpoint="+dst, "-o", ro, ds)
	} else {
		sds, err2 := z.dataset(src)
		if err2 != nil {
			return err2
		}
		snap := sds + "@clone-" + filepath.Base(dst)
		_, _ = z.X("zfs", "destroy", snap) // a leftover of a crash; fails harmlessly while cloned
		if _, err = z.X("zfs", "snapshot", snap); err != nil {
			return err
		}
		_, err = z.X("zfs", "clone", "-o", "mountpoint="+dst, "-o", ro, snap, ds)
	}
	if err != nil && !createdUnmounted(err) {
		return err
	}
	_, err = z.X("zfs", "mount", ds) // unprivileged create/clone doesn't mount
	if err != nil && strings.Contains(err.Error(), "already mounted") {
		err = nil
	}
	return err
}

// createdUnmounted: zfs create/clone by a delegated (non-root) user exits 1
// after creating the dataset ("filesystem successfully created, but it may
// only be mounted by root"); the dataset exists and is mounted next with
// CAP_SYS_ADMIN (zfs mount).
func createdUnmounted(err error) bool {
	return strings.Contains(err.Error(), "successfully created, but it may only be mounted by root")
}

// Delete destroys a dataset and the per-clone snapshot it was cloned
// from. Absent is no error. A base that still has clones is retired
// instead (renamed away, unmounted) and destroyed by a later Delete.
func (z *ZFS) Delete(path string) error {
	ds, err := z.dataset(path)
	if err != nil {
		return err
	}
	defer z.collectRetired()
	origin, _ := z.X("zfs", "get", "-H", "-o", "value", "origin", ds)
	if _, err := z.X("zfs", "destroy", "-r", ds); err != nil {
		switch {
		case strings.Contains(err.Error(), "does not exist"):
			_ = os.Remove(path) // a stale, empty mountpoint dir
			return nil
		case strings.Contains(err.Error(), "dependent clones"):
			return z.retire(ds, path)
		}
		return err
	}
	if o := strings.TrimSpace(origin); o != "" && o != "-" && strings.Contains(o, "@clone-") {
		_, _ = z.X("zfs", "destroy", o) // the per-clone snapshot of its source
	}
	// zfs leaves the (now empty) mountpoint directory; the pool tests slot
	// existence by path, so remove it (rmdir: never anything with content)
	_ = os.Remove(path)
	return nil
}

// retire moves a base that still has clones out of the pool's way.
func (z *ZFS) retire(ds, path string) error {
	now := time.Now
	if z.Now != nil {
		now = z.Now
	}
	to := fmt.Sprintf("%s/retired-%s-%d", z.root, filepath.Base(path), now().UnixNano())
	if _, err := z.X("zfs", "set", "mountpoint=none", ds); err != nil {
		return fmt.Errorf("retire %s: %w", ds, err)
	}
	if _, err := z.X("zfs", "rename", ds, to); err != nil {
		return fmt.Errorf("retire %s: %w", ds, err)
	}
	_ = os.Remove(path)
	return nil
}

// collectRetired destroys retired bases whose clones are gone.
func (z *ZFS) collectRetired() {
	out, err := z.X("zfs", "list", "-H", "-o", "name", "-d", "1", "-t", "filesystem", z.root)
	if err != nil {
		return
	}
	for _, ds := range strings.Split(out, "\n") {
		if strings.HasPrefix(ds, z.root+"/retired-") {
			_, _ = z.X("zfs", "destroy", "-r", ds) // fails while clones remain: next time
		}
	}
}

// Freeze copies the prepared stage src into the independent read-only
// base dst (zfs send | receive; a clone would pin src and the runner's
// clone behind it).
func (z *ZFS) Freeze(src, dst string) error {
	sds, err := z.dataset(src)
	if err != nil {
		return err
	}
	dds, err := z.dataset(dst)
	if err != nil {
		return err
	}
	snap := sds + "@freeze"
	_, _ = z.X("zfs", "destroy", snap)
	if _, err := z.X("zfs", "snapshot", snap); err != nil {
		return err
	}
	pipe := z.Pipe
	if pipe == nil {
		pipe = systemPipe
	}
	err = pipe([]string{"zfs", "send", snap},
		[]string{"zfs", "receive", "-u", "-o", "readonly=on", "-o", "mountpoint=" + dst, dds})
	if err != nil && !createdUnmounted(err) {
		return err
	}
	_, _ = z.X("zfs", "destroy", snap)          // the stage's
	_, _ = z.X("zfs", "destroy", dds+"@freeze") // received along with the data
	_, err = z.X("zfs", "mount", dds)
	if err != nil && strings.Contains(err.Error(), "already mounted") {
		err = nil
	}
	return err
}

// systemPipe runs send | receive.
func systemPipe(send, recv []string) error {
	s := exec.Command(send[0], send[1:]...)
	r := exec.Command(recv[0], recv[1:]...)
	out, err := s.StdoutPipe()
	if err != nil {
		return err
	}
	r.Stdin = out
	var serr, rerr strings.Builder
	s.Stderr, r.Stderr, r.Stdout = &serr, &rerr, &rerr
	if err := r.Start(); err != nil {
		return err
	}
	if err := s.Run(); err != nil {
		_ = r.Process.Kill()
		_ = r.Wait()
		return fmt.Errorf("%s: %w: %s", strings.Join(send, " "), err, strings.TrimSpace(serr.String()))
	}
	if err := r.Wait(); err != nil {
		return fmt.Errorf("%s: %w: %s", strings.Join(recv, " "), err, strings.TrimSpace(rerr.String()))
	}
	return nil
}

// Rename moves a slot (active -> previous, latest -> active) together with
// its mountpoint, so the pool's path logic holds.
func (z *ZFS) Rename(from, to string) error {
	fds, err := z.dataset(from)
	if err != nil {
		return err
	}
	tds, err := z.dataset(to)
	if err != nil {
		return err
	}
	if _, err := z.X("zfs", "rename", fds, tds); err != nil {
		return err
	}
	if _, err = z.X("zfs", "set", "mountpoint="+to, tds); err != nil {
		return err
	}
	// the old, now empty mountpoint dir would make the slot look present
	_ = os.Remove(from)
	return nil
}

func (z *ZFS) prop(path, name string) (int64, error) {
	ds, err := z.dataset(path)
	if err != nil {
		return 0, err
	}
	out, err := z.X("zfs", "get", "-H", "-p", "-o", "value", name, ds)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(out), 10, 64)
}

// Total: referenced bytes (shared blocks included).
func (z *ZFS) Total(path string) (int64, error) { return z.prop(path, "referenced") }

// Exclusive: bytes written since the clone's origin snapshot.
func (z *ZFS) Exclusive(path string) (int64, error) { return z.prop(path, "written") }

// Limit sets refquota (referenced bytes: base + growth; 0 = none).
func (z *ZFS) Limit(path string, bytes int64) error {
	ds, err := z.dataset(path)
	if err != nil {
		return err
	}
	v := "none"
	if bytes > 0 {
		v = strconv.FormatInt(bytes, 10)
	}
	_, err = z.X("zfs", "set", "refquota="+v, ds)
	return err
}

// Free: the pool's available bytes for the root dataset.
func (z *ZFS) Free(dir string) (int64, error) {
	root, err := z.rootOf(dir)
	if err != nil {
		return 0, err
	}
	out, err := z.X("zfs", "get", "-H", "-p", "-o", "value", "available", root)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(out), 10, 64)
}

// Size: the root dataset's used + available (Sizer; statfs on a dataset
// mountpoint reports only that dataset).
func (z *ZFS) Size(dir string) (int64, error) {
	root, err := z.rootOf(dir)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, prop := range []string{"used", "available"} {
		out, err := z.X("zfs", "get", "-H", "-p", "-o", "value", prop, root)
		if err != nil {
			return 0, err
		}
		v, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
		if err != nil {
			return 0, err
		}
		total += v
	}
	return total, nil
}
