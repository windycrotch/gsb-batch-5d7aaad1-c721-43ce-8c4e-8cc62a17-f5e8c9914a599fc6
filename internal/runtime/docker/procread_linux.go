//go:build linux

package docker

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// readInRoot reads one small regular file at path, resolved inside root as
// if root were "/" (openat2 RESOLVE_IN_ROOT): absolute symlinks and ".."
// planted by a job stay inside the runner's filesystem, so the (root) daemon
// cannot be steered to a host file. Max 1 MiB.
func readInRoot(root, path string) ([]byte, error) {
	rfd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", root, err)
	}
	defer unix.Close(rfd)
	how := unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK | unix.O_NOCTTY,
		Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS,
	}
	fd, err := unix.Openat2(rfd, strings.TrimLeft(path, "/"), &how)
	if err != nil {
		return nil, fmt.Errorf("open %s in the runner: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New(path + " in the runner is not a regular file")
	}
	return io.ReadAll(io.LimitReader(f, 1<<20))
}
