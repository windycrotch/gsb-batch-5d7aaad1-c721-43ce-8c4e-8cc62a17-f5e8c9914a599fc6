//go:build windows

package fswatcher

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// TestWindowsAddPathRollsBackOnRealMountFailure drives a genuine platform-layer
// failure: an exclusive handle (share mode 0) on the target directory makes
// CreateFile(FILE_LIST_DIRECTORY) fail with a sharing violation even though the
// path validates normally. It then checks that the failed AddPath left no
// trace and that the same path can be added once the handle is released.
func TestWindowsAddPathRollsBackOnRealMountFailure(t *testing.T) {
	base := canonicalTempDir(t)
	target := canonicalTempDir(t)
	impl, cancel, done := startInjectedWatcher(t, base, nil, nil)
	defer stopWatch(t, cancel, done)

	utf16, err := windows.UTF16PtrFromString(target)
	require.NoError(t, err)
	holder, err := windows.CreateFile(utf16, windows.FILE_LIST_DIRECTORY, 0, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	require.NoError(t, err)

	require.Error(t, impl.AddPath(target), "mount must fail while the directory is held with no sharing")
	require.NotContains(t, impl.Paths(), target, "failed mount must not appear in Paths()")
	impl.pathMu.RLock()
	_, aliasExists := impl.watchAliases[mustAbs(t, target)]
	_, registered := impl.watchedPaths[target]
	impl.pathMu.RUnlock()
	require.False(t, aliasExists, "failed mount must not leave an alias")
	require.False(t, registered, "failed mount must not leave a registry entry")

	require.NoError(t, windows.Close(holder))
	require.NoError(t, impl.AddPath(target), "re-adding after releasing the conflicting handle must succeed")
	require.Contains(t, impl.Paths(), target)

	// The retried path must actually deliver events.
	file := filepath.Join(target, "after-retry.txt")
	require.NoError(t, os.WriteFile(file, []byte("data"), 0o600))
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case ev := <-impl.Events():
			if ev.Path == file {
				return
			}
		case <-deadline.C:
			t.Fatal("re-added path did not deliver events")
		}
	}
}
