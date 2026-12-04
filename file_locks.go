package main

import (
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// pathKey normalizes a filesystem path into a stable key for comparisons and lock lookups.
// Windows filesystems are case-insensitive, so Windows paths are folded to lower case there.
// Paths are cleaned first so that equivalent spellings map to the same key.
func pathKey(p string) string {
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

// samePath reports whether two paths point to the same location.
func samePath(a string, b string) bool {
	return pathKey(a) == pathKey(b)
}

// directoryLockRegistry holds one mutex per server directory. It serializes the whole lifecycle of
// a transactional batch request (validation, execution and rollback) on a directory, so that a
// later batch cannot validate against state which a still-running batch has not committed yet,
// and so that a rollback cannot overwrite changes committed by another batch.
//
// Entries are intentionally never removed. The number of server directories is bounded by the
// configuration, and keeping entries forever avoids reference-counting races entirely.
var directoryLockRegistry = struct {
	sync.Mutex
	locks map[string]*sync.Mutex
}{locks: make(map[string]*sync.Mutex)}

// directoryLockKey normalizes a server directory into a stable registry key.
func directoryLockKey(directory string) string {
	key := pathKey(directory)
	if abs, err := filepath.Abs(key); err == nil {
		key = pathKey(abs)
	}
	return key
}

// directoryLock returns the mutex responsible for serializing transactional file operations on
// the given server directory. The caller should Lock it around the whole transaction and Unlock
// it afterwards. The returned pointer is stable for the lifetime of the process.
func directoryLock(directory string) *sync.Mutex {
	key := directoryLockKey(directory)
	directoryLockRegistry.Lock()
	defer directoryLockRegistry.Unlock()
	mutex, ok := directoryLockRegistry.locks[key]
	if !ok {
		mutex = &sync.Mutex{}
		directoryLockRegistry.locks[key] = mutex
	}
	return mutex
}
