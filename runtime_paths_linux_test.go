//go:build linux

package fswatcher

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestLinuxAddPathRollsBackOnRealMountFailure exercises a genuine platform-layer
// failure on inotify: a directory without read permission fails
// inotify_add_watch with EACCES even though stat succeeds, so AddPath reaches the
// native mount and fails there. The failed AddPath must leave no trace and the
// same path must be addable once permissions are restored.
func TestLinuxAddPathRollsBackOnRealMountFailure(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
	base := canonicalTempDir(t)
	target := canonicalTempDir(t)
	impl, cancel, done := startInjectedWatcher(t, base, nil, nil)
	defer stopWatch(t, cancel, done)

	require.NoError(t, os.Chmod(target, 0o300)) // write+exec only: readable stat, unreadable listing
	defer func() { _ = os.Chmod(target, 0o700) }()

	err := impl.AddPath(target)
	require.Error(t, err, "native mount must fail on a directory without read permission")
	require.NotContains(t, impl.Paths(), target, "failed mount must not appear in Paths()")
	impl.pathMu.RLock()
	_, aliasExists := impl.watchAliases[mustAbs(t, target)]
	_, registered := impl.watchedPaths[target]
	impl.pathMu.RUnlock()
	require.False(t, aliasExists, "failed mount must not leave an alias")
	require.False(t, registered, "failed mount must not leave a registry entry")

	require.NoError(t, os.Chmod(target, 0o700))
	require.NoError(t, impl.AddPath(target), "re-adding after restoring permissions must succeed")
	require.Contains(t, impl.Paths(), target)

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
