// Package diskimg provides true hard disk caps (rfc GHA-009): an ext4 file
// system in an image file of exactly the cap, loop-mounted where the data
// lives. Used for each runner's own disk (runner.resources.max.diskMB); the same helper
// backs registryCache.storage.image and volume images.
//
// Images are sparse unless Preallocate (then fallocate reserves the space
// now). Mounted nodev,nosuid (+noexec when asked). Growing is online
// (resize2fs), shrinking is refused.
package diskimg

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Image describes one image file and its mount point.
type Image struct {
	File        string // image file
	Mount       string // mount point
	SizeMB      int64
	Preallocate bool
	NoExec      bool
	// FS: a registered file system (filesystems.go); "" = ext4.
	FS string
}

func (im Image) fs() string {
	if im.FS == "" {
		return "ext4"
	}
	return im.FS
}

// Exec runs a command (faked in tests).
type Exec func(name string, args ...string) (string, error)

// Mount operations (syscalls on Linux; replaced in tests).
var (
	mountLoop       = sysMountLoop
	unmount         = sysUnmount
	loopDevOf       = sysLoopDevOf
	refreshCapacity = sysRefreshCapacity
	loopDirectIO    = sysLoopDirectIO
	setLoopDirectIO = sysSetLoopDirectIO
	noCOW           = sysNoCOW
)

// System runs real commands.
func System(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// Ensure creates (if missing), grows (if smaller) and mounts the image.
// Idempotent: an already mounted image of the right size is left alone.
func Ensure(x Exec, im Image) (string, error) {
	if im.SizeMB < 1 {
		return "", errors.New("diskimg: size must be >= 1 MB")
	}
	if err := os.MkdirAll(filepath.Dir(im.File), 0o700); err != nil {
		return "", err
	}
	if err := os.MkdirAll(im.Mount, 0o755); err != nil {
		return "", err
	}
	fs, err := lookupFS(im.fs())
	if err != nil {
		return "", err
	}
	action, err := sizeImage(x, im, fs)
	if err != nil {
		return "", err
	}
	if !mounted(im.Mount) {
		if err := mountLoop(im.File, im.Mount, fs, im.NoExec); err != nil {
			return "", err
		}
	}
	if action == "grown" {
		if err := growFS(x, im.Mount, fs); err != nil {
			return "", err
		}
	}
	return action, nil
}

// sizeImage makes the image file exactly im.SizeMB: creates and formats it
// if missing ("created"), extends it if smaller ("grown"), else "kept".
// Shrinking is refused.
func sizeImage(x Exec, im Image, fs FS) (string, error) {
	want := im.SizeMB << 20
	st, err := os.Stat(im.File)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := createImage(x, im, fs, want); err != nil {
			return "", err
		}
		return "created", nil
	case err != nil:
		return "", err
	case st.Size() > want:
		return "", fmt.Errorf("diskimg %s: is %d MB, configured %d MB: shrinking is not supported (remove the image to recreate it)", im.File, st.Size()>>20, im.SizeMB)
	case st.Size() < want:
		if err := os.Truncate(im.File, want); err != nil {
			return "", err
		}
		return "grown", nil
	}
	return "kept", nil
}

// createImage creates a new sparse image file of want bytes (fallocated
// with Preallocate) and formats it ext4. A failed fallocate/mkfs removes it.
func createImage(x Exec, im Image, fs FS, want int64) error {
	f, err := os.OpenFile(im.File, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	err = f.Truncate(want)
	f.Close()
	if err != nil {
		return err
	}
	if im.Preallocate {
		if _, err := x("fallocate", "-l", strconv.FormatInt(want, 10), im.File); err != nil {
			_ = os.Remove(im.File)
			return err
		}
	}
	if err := noCOW(im.File); err != nil {
		_ = os.Remove(im.File)
		return err
	}
	mkfs := fs.Mkfs(im.File)
	if _, err := x(mkfs[0], mkfs[1:]...); err != nil {
		_ = os.Remove(im.File)
		return err
	}
	return nil
}

// growFS makes the loop device behind the mount see the grown file and
// resizes the file system online.
func growFS(x Exec, mount string, fs FS) error {
	mount = filepath.Clean(mount)
	dev, err := loopDevOf(mount)
	if err != nil {
		return err
	}
	if err := refreshCapacity(dev); err != nil {
		return err
	}
	grow := fs.Grow(dev, mount)
	_, err = x(grow[0], grow[1:]...)
	return err
}

// DirectIO makes sure the loop device mounted on mount uses direct I/O:
// devices set up by this package ask for it at attach time; devices
// attached by an older version (or by hand) are switched online. Returns
// whether it is on afterwards; false with a nil error means the kernel
// refused (the backing file system can't do direct I/O at the loop's
// block size), which is not fatal: the image works buffered, slower.
func DirectIO(mount string) (bool, error) {
	dev, err := loopDevOf(filepath.Clean(mount))
	if err != nil {
		return false, err
	}
	if on, err := loopDirectIO(dev); err == nil && on {
		return true, nil
	}
	if err := setLoopDirectIO(dev); err != nil {
		return false, nil // EINVAL: not supported here; stays buffered
	}
	return loopDirectIO(dev)
}

// Remove unmounts and deletes the image (runner removal). Missing = ok.
func Remove(x Exec, im Image) error {
	if mounted(im.Mount) {
		if err := unmount(im.Mount); err != nil {
			return err
		}
	}
	_ = os.Remove(im.Mount)
	if err := os.Remove(im.File); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// mountsFile is /proc/self/mountinfo (overridable in tests).
var mountsFile = "/proc/self/mountinfo"

func mounted(dir string) bool {
	b, err := os.ReadFile(mountsFile)
	if err != nil {
		return false
	}
	clean := filepath.Clean(dir)
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) > 4 && f[4] == clean {
			return true
		}
	}
	return false
}

// Grow grows a mounted image online to im.SizeMB (a running daemon's
// config reload; rfc GHA-032). Unlike Ensure it never creates or mounts:
// the image must exist and be mounted at im.Mount. Returns "grown" or
// "kept"; a smaller size is refused (shrinking is not supported).
// Needs CAP_SYS_ADMIN (loop capacity, resize) and write access to the file.
func Grow(x Exec, im Image) (string, error) {
	fs, err := lookupFS(im.fs())
	if err != nil {
		return "", err
	}
	st, err := os.Stat(im.File)
	if err != nil {
		return "", fmt.Errorf("diskimg grow %s: %w", im.File, err)
	}
	if !mounted(im.Mount) {
		return "", fmt.Errorf("diskimg grow %s: not mounted at %s", im.File, im.Mount)
	}
	want := im.SizeMB << 20
	switch {
	case st.Size() == want:
		return "kept", nil
	case st.Size() > want:
		return "", fmt.Errorf("diskimg %s: is %d MB, configured %d MB: shrinking is not supported", im.File, st.Size()>>20, im.SizeMB)
	}
	if err := extend(x, im, want); err != nil {
		return "", err
	}
	if err := growFS(x, im.Mount, fs); err != nil {
		return "", err
	}
	return "grown", nil
}

// extend makes the file want bytes (fallocated with Preallocate).
func extend(x Exec, im Image, want int64) error {
	if im.Preallocate {
		_, err := x("fallocate", "-l", strconv.FormatInt(want, 10), im.File)
		return err
	}
	return os.Truncate(im.File, want)
}
