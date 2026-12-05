//go:build !windows

package wal

import "os"

// syncFile flushes the named file's contents to stable storage on platforms
// that accept fsync on a read-only file descriptor, including the Linux
// deployment target.
//
// Parameters:
//   - path: identifies the file whose contents must be made durable.
//
// Returns:
//   - error: reports a failure opening the file or its fsync.
func syncFile(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() {
		_ = file.Close()
	}()
	return file.Sync()
}

// syncDirectory flushes directory-entry changes (creates, renames, and
// unlinks within path) to stable storage on platforms that support
// directory file descriptors, including the Linux deployment target.
//
// Parameters:
//   - path: is the directory whose entry changes must be made durable.
//
// Returns:
//   - error: reports a failure opening the directory or its fsync.
func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() {
		_ = dir.Close()
	}()
	return dir.Sync()
}
