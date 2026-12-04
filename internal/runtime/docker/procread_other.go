//go:build !linux

package docker

import "errors"

// readInRoot needs openat2 (Linux): elsewhere there is no fallback.
func readInRoot(_, _ string) ([]byte, error) {
	return nil, errors.New("reading a runner file through its root needs Linux")
}
