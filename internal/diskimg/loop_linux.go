//go:build linux

package diskimg

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Loop mounts are done with syscalls, not mount(8): util-linux treats a
// non-root uid as a "user mount" and refuses loop setup even with
// CAP_SYS_ADMIN, which is exactly the dropped daemon (rfc GHA-009).
// Needs CAP_SYS_ADMIN (mount, LOOP_*) and access to /dev/loop* (root:disk
// 0660: CAP_DAC_OVERRIDE).

func sysMountLoop(file, dir string, fs FS, noexec bool) error {
	ctl, err := os.OpenFile("/dev/loop-control", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open /dev/loop-control: %w", err)
	}
	defer ctl.Close()
	img, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer img.Close()
	for attempt := 0; attempt < 5; attempt++ {
		n, err := unix.IoctlRetInt(int(ctl.Fd()), unix.LOOP_CTL_GET_FREE)
		if err != nil {
			return fmt.Errorf("get free loop device: %w", err)
		}
		dev := fmt.Sprintf("/dev/loop%d", n)
		lf, err := os.OpenFile(dev, os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("open %s: %w", dev, err)
		}
		cfg := unix.LoopConfig{Fd: uint32(img.Fd())}
		// autoclear: detached when unmounted. Direct I/O: the loop device
		// reads/writes the image file bypassing the host's page cache (the
		// file system inside caches already); without it every write is
		// cached twice and big writes ran at ~1/3 of native (QUESTIONS Q9).
		// The kernel silently falls back to buffered I/O when the backing
		// file system can't do it: see DirectIO.
		cfg.Info.Flags = unix.LO_FLAGS_AUTOCLEAR | unix.LO_FLAGS_DIRECT_IO
		copy(cfg.Info.File_name[:], file)
		err = unix.IoctlLoopConfigure(int(lf.Fd()), &cfg)
		if err == unix.EBUSY {
			lf.Close()
			continue // raced with another user of that device
		}
		if err != nil {
			lf.Close()
			return fmt.Errorf("configure %s: %w", dev, err)
		}
		err = unix.Mount(dev, dir, fs.Name, mountFlags(fs, noexec), fs.MountData)
		lf.Close() // autoclear: the mount keeps the device bound
		if err != nil {
			return fmt.Errorf("mount %s on %s: %w", dev, dir, err)
		}
		return nil
	}
	return fmt.Errorf("no free loop device for %s", file)
}

func sysUnmount(dir string) error {
	if err := unix.Unmount(dir, 0); err != nil {
		if err2 := unix.Unmount(dir, unix.MNT_DETACH); err2 != nil {
			return fmt.Errorf("unmount %s: %w", dir, err)
		}
	}
	return nil
}

// sysLoopDevOf finds the loop device mounted on dir (from mountinfo).
func sysLoopDevOf(dir string) (string, error) {
	b, err := os.ReadFile(mountsFile)
	if err != nil {
		return "", err
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) > 4 && f[4] == dir {
			for i, x := range f {
				if x == "-" && i+2 < len(f) && strings.HasPrefix(f[i+2], "/dev/loop") {
					return f[i+2], nil
				}
			}
		}
	}
	return "", fmt.Errorf("no loop device mounted on %s", dir)
}

// sysLoopDirectIO reports whether dev uses direct I/O
// (/sys/block/loopN/loop/dio).
func sysLoopDirectIO(dev string) (bool, error) {
	b, err := os.ReadFile(filepath.Join(sysBlock, filepath.Base(dev), "loop", "dio"))
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(b)) == "1", nil
}

// sysSetLoopDirectIO switches direct I/O on an attached (even mounted)
// loop device (LOOP_SET_DIRECT_IO, online since kernel 4.4).
func sysSetLoopDirectIO(dev string) error {
	f, err := os.OpenFile(dev, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return unix.IoctlSetInt(int(f.Fd()), unix.LOOP_SET_DIRECT_IO, 1)
}

// sysNoCOW marks a new, empty image file No_COW (chattr +C) when it lives
// on btrfs: copy-on-write would fragment a big file rewritten in place.
// Elsewhere (ext4, xfs) the flag doesn't exist; that is not an error.
func sysNoCOW(file string) error {
	f, err := os.OpenFile(file, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &st); err != nil || st.Type != unix.BTRFS_SUPER_MAGIC {
		return nil
	}
	fl, err := unix.IoctlGetInt(int(f.Fd()), unix.FS_IOC_GETFLAGS)
	if err != nil {
		return err
	}
	return unix.IoctlSetPointerInt(int(f.Fd()), unix.FS_IOC_SETFLAGS, fl|fsNoCOWFl)
}

// fsNoCOWFl is FS_NOCOW_FL (linux/fs.h).
const fsNoCOWFl = 0x00800000

// sysBlock is /sys/block (overridable in tests).
var sysBlock = "/sys/block"

// sysRefreshCapacity tells the loop device the backing file grew.
func sysRefreshCapacity(dev string) error {
	f, err := os.OpenFile(dev, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	_, _, e := unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.LOOP_SET_CAPACITY, 0)
	if e != 0 {
		return e
	}
	return nil
}

// mountFlags: the VFS flags of an image mount (nodev,nosuid always).
func mountFlags(fs FS, noexec bool) uintptr {
	flags := uintptr(unix.MS_NODEV | unix.MS_NOSUID)
	if noexec {
		flags |= unix.MS_NOEXEC
	}
	if fs.NoAtime {
		flags |= unix.MS_NOATIME
	}
	return flags
}
