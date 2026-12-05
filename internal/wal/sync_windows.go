//go:build windows

package wal

import (
	"fmt"
	"os"
)

// syncFile flushes the named file's contents to stable storage on Windows.
// FlushFileBuffers requires a handle opened with write access, so the POSIX
// read-only open used on Unix fails here with "Access is denied". Spool files
// are created for the current user with write permission, so opening the
// existing file read-write and syncing preserves the evidence-durability
// intent of the quarantine path without mutating its contents.
//
// Parameters:
//   - path: identifies the file whose contents must be made durable.
//
// Returns:
//   - error: reports a failure reopening the file for writing or its flush.
func syncFile(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() {
		_ = file.Close()
	}()
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync file %s: %w", path, err)
	}
	return nil
}

// syncDirectory reports directory-entry durability on Windows. The Windows
// kernel does not permit fsync on a handle opened for a directory: Go's
// os.File.Sync fails with "Access is denied" for every directory handle, so
// emulating the POSIX call would turn every spool rename into a permanent
// error and wedge the durable writer's retry loop. Directory metadata is
// flushed through the filesystem cache by the rename and unlink operations
// themselves; the adjacent file-level syncs still force batch contents to
// disk before a spool is finalized, so no persisted frame loses its data
// durability boundary on this platform.
//
// Parameters:
//   - path: is the directory whose POSIX-style fsync is being emulated; it is
//     retained for signature parity with the non-Windows implementation.
//
// Returns:
//   - error: is always nil on Windows.
func syncDirectory(path string) error {
	return nil
}
