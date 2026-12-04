package clonevol

import "golang.org/x/sys/unix"

// StatFS returns the size and the free (available to unprivileged users)
// bytes of the file system holding path.
func StatFS(path string) (size, free int64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	return int64(st.Blocks) * int64(st.Bsize), int64(st.Bavail) * int64(st.Bsize), nil
}

// HostLayer is the file system holding path (a sparse image file grows
// into it) as a space layer.
func HostLayer(path string) Layer {
	return Layer{Name: "host", Stat: func() (int64, int64, error) { return StatFS(path) }}
}

// Sizer is an optional backend ability: the pool file system's total size
// (zfs: used + available of the root dataset). Without it the pool layer
// uses statfs.
type Sizer interface {
	Size(dir string) (int64, error)
}
