package diskimg

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// FS is a file system an image can hold (Strategy, registered by name).
type FS struct {
	Name string
	// Mkfs: the command formatting file (argv).
	Mkfs func(file string) []string
	// Grow: the command growing the mounted file system online to the
	// loop device's new size (argv).
	Grow func(dev, mount string) []string
	// MountData: file-system specific mount options passed to mount(2) as
	// data ("" = none). Never VFS flags such as noatime: those are flags
	// (NoAtime), and the kernel rejects them here with EINVAL (found live).
	MountData string
	// NoAtime: mount with MS_NOATIME.
	NoAtime bool
}

var (
	fsMu sync.RWMutex
	fss  = map[string]FS{}
)

// RegisterFS adds a file system; called from init. A duplicate name is a
// programming error.
func RegisterFS(fs FS) {
	fsMu.Lock()
	defer fsMu.Unlock()
	if _, dup := fss[fs.Name]; dup {
		panic("diskimg: duplicate file system " + fs.Name)
	}
	fss[fs.Name] = fs
}

func lookupFS(name string) (FS, error) {
	fsMu.RLock()
	defer fsMu.RUnlock()
	if fs, ok := fss[name]; ok {
		return fs, nil
	}
	names := make([]string, 0, len(fss))
	for n := range fss {
		names = append(names, n)
	}
	sort.Strings(names)
	return FS{}, fmt.Errorf("diskimg: file system %q is not available (have: %s)", name, strings.Join(names, ", "))
}

func init() {
	// ext4: runner disks and the registry cache (rfc GHA-009).
	RegisterFS(FS{Name: "ext4",
		Mkfs: func(f string) []string {
			return []string{"mkfs.ext4", "-q", "-F", "-m", "0", "-E", "lazy_itable_init=1,lazy_journal_init=1", f}
		},
		Grow: func(dev, _ string) []string { return []string{"resize2fs", dev} }})
	// btrfs: a cloned volume's pool (rfc GHA-032). discard=async: deleted
	// clones punch holes in the sparse image instead of keeping it full.
	RegisterFS(FS{Name: "btrfs", MountData: "discard=async", NoAtime: true,
		Mkfs: func(f string) []string { return []string{"mkfs.btrfs", "-q", "-f", f} },
		Grow: func(_, mount string) []string { return []string{"btrfs", "filesystem", "resize", "max", mount} }})
}
