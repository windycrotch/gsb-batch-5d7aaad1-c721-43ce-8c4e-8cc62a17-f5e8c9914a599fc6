package fswatcher

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// startInjectedWatcher starts a real watcher on base but routes runtime
// AddPath/DropPath platform operations through the supplied hooks. The initial
// base watch still uses the real backend, so events flow normally.
func startInjectedWatcher(t *testing.T, base string, addFn func(*WatchPath) error, removeFn func(string) error) (*watcher, context.CancelFunc, chan error) {
	t.Helper()
	ready := make(chan struct{})
	w, err := New(WithPath(base), WithReadyChannel(ready), WithCooldown(time.Millisecond), WithSeverity(SeverityNone))
	require.NoError(t, err)
	impl := w.(*watcher)
	impl.watchAddFn = addFn
	impl.watchRemoveFn = removeFn
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Watch(ctx) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("startup failed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not become ready")
	}
	return impl, cancel, done
}

func stopWatch(t *testing.T, cancel context.CancelFunc, done chan error) {
	t.Helper()
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("watch did not stop")
	}
}

// TestAddPathRollsBackPlatformMountFailure verifies that a failed platform
// mount leaves no trace: watchedPaths, the alias table, the root index and the
// platform watch all return to the pre-call state, and the same path can be
// added again successfully once the backend recovers.
func TestAddPathRollsBackPlatformMountFailure(t *testing.T) {
	base := canonicalTempDir(t)
	target := canonicalTempDir(t)
	mountErr := errors.New("platform mount failed")

	var mu sync.Mutex
	fail := true
	adds := 0
	impl, cancel, done := startInjectedWatcher(t, base,
		func(*WatchPath) error {
			mu.Lock()
			defer mu.Unlock()
			adds++
			if fail {
				return mountErr
			}
			return nil
		},
		nil)
	defer stopWatch(t, cancel, done)

	require.ErrorIs(t, impl.AddPath(target), mountErr)
	require.NotContains(t, impl.Paths(), target, "failed mount must not appear in Paths()")
	alias := mustAbs(t, target)
	impl.pathMu.RLock()
	_, aliasExists := impl.watchAliases[alias]
	_, registered := impl.watchedPaths[target]
	rootIndexHas := impl.rootIndex.find(target)
	impl.pathMu.RUnlock()
	require.False(t, aliasExists, "failed mount must not leave an alias")
	require.False(t, registered, "failed mount must not leave a registry entry")
	require.Nil(t, rootIndexHas, "failed mount must not leave a root-index entry")

	// Recover the backend and retry the same path: it must succeed and be fully
	// registered (including the alias and root index).
	mu.Lock()
	fail = false
	mu.Unlock()
	require.NoError(t, impl.AddPath(target), "re-adding after backend recovery must succeed")
	require.Contains(t, impl.Paths(), target)
	impl.pathMu.RLock()
	_, aliasExists = impl.watchAliases[alias]
	indexed := impl.rootIndex.find(target)
	impl.pathMu.RUnlock()
	require.True(t, aliasExists)
	require.NotNil(t, indexed)
	mu.Lock()
	require.Equal(t, 2, adds, "one failed mount plus one successful retry")
	mu.Unlock()
}

// TestAddPathConcurrentSamePathSingleWinner verifies exactly one of many
// concurrent AddPath calls for the same directory succeeds.
func TestAddPathConcurrentSamePathSingleWinner(t *testing.T) {
	base := canonicalTempDir(t)
	target := canonicalTempDir(t)
	impl, cancel, done := startInjectedWatcher(t, base, nil, nil)
	defer stopWatch(t, cancel, done)

	const workers = 16
	var mu sync.Mutex
	successes := 0
	alreadyWatched := 0
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := impl.AddPath(target)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				successes++
			case err.Error() == newError("AddPath", target, errors.New("path is already being watched")).Error():
				alreadyWatched++
			}
		}()
	}
	close(start)
	wg.Wait()
	require.Equal(t, 1, successes, "exactly one AddPath must succeed")
	require.Equal(t, workers-1, alreadyWatched, "all losers must report already-watched")
	require.Contains(t, impl.Paths(), target)
}

// TestAddDropPathFinalStateMatchesLastSuccess interleaves AddPath and DropPath
// for one directory from several goroutines, then verifies at quiescence that
// Paths() is consistent: no ghost entry remains, a fresh AddPath succeeds and
// is listed, and a subsequent DropPath succeeds and removes it.
func TestAddDropPathFinalStateMatchesLastSuccess(t *testing.T) {
	base := canonicalTempDir(t)
	target := canonicalTempDir(t)
	impl, cancel, done := startInjectedWatcher(t, base, nil, nil)
	defer stopWatch(t, cancel, done)

	contains := func() bool {
		for _, p := range impl.Paths() {
			if p == target {
				return true
			}
		}
		return false
	}

	const workers = 8
	const iterations = 40
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			for j := range iterations {
				if (seed+j)%2 == 0 {
					_ = impl.AddPath(target)
				} else {
					_ = impl.DropPath(target)
				}
			}
		}(i)
	}
	wg.Wait()

	// After the dust settles, AddPath must either report success or
	// already-watched; any other error indicates corrupt state.
	if err := impl.AddPath(target); err != nil {
		require.Contains(t, err.Error(), "already being watched", "unexpected AddPath error after concurrency: %v", err)
	}
	require.True(t, contains(), "path must be watched after a successful or already-watched AddPath")

	require.NoError(t, impl.DropPath(target))
	require.False(t, contains(), "path must be absent after a successful DropPath")
	require.Len(t, impl.Paths(), 1, "only the initial base path should remain: %v", impl.Paths())

	// And the watcher must remain fully usable afterwards.
	require.NoError(t, impl.AddPath(target))
	require.True(t, contains())
	require.NoError(t, impl.DropPath(target))
	require.False(t, contains())
}

// TestDropPathRetainsOnPlatformRemoveFailure verifies that a failed platform
// removal leaves the directory registered and still delivering events, and that
// a later successful DropPath removes it.
func TestDropPathRetainsOnPlatformRemoveFailure(t *testing.T) {
	base := canonicalTempDir(t)
	target := canonicalTempDir(t)
	removeErr := errors.New("platform remove failed")

	var mu sync.Mutex
	fail := true
	impl, cancel, done := startInjectedWatcher(t, base, nil,
		func(string) error {
			mu.Lock()
			defer mu.Unlock()
			if fail {
				return removeErr
			}
			return nil
		})
	defer stopWatch(t, cancel, done)

	require.NoError(t, impl.AddPath(target))
	require.Contains(t, impl.Paths(), target)

	require.ErrorIs(t, impl.DropPath(target), removeErr)
	require.Contains(t, impl.Paths(), target, "failed removal must keep the path watched")

	// Events must still be delivered for the retained path.
	file := filepath.Join(target, "still-delivered.txt")
	require.NoError(t, os.WriteFile(file, []byte("data"), 0o600))
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case ev := <-impl.Events():
			if ev.Path == file {
				goto retained
			}
		case <-deadline.C:
			t.Fatal("retained path stopped delivering events after failed removal")
		}
	}
retained:
	mu.Lock()
	fail = false
	mu.Unlock()
	require.NoError(t, impl.DropPath(target))
	require.NotContains(t, impl.Paths(), target)
}

// TestAddPathHoldsOpsMuDuringInFlightShutdown verifies the race where shutdown
// begins while a platform mount is in progress: the mount completes after
// Close/context-cancel has taken effect, so AddPath must roll back instead of
// returning success for a root the backend is about to tear down.
func TestAddPathHoldsOpsMuDuringInFlightShutdown(t *testing.T) {
	for _, trigger := range []string{"close", "cancel"} {
		t.Run(trigger, func(t *testing.T) {
			base := canonicalTempDir(t)
			target := canonicalTempDir(t)
			entered := make(chan struct{})
			release := make(chan struct{})
			var impl *watcher
			impl, cancel, done := startInjectedWatcher(t, base,
				func(*WatchPath) error {
					close(entered)
					<-release // block inside the mount while shutdown starts
					return nil
				}, nil)
			consumed := false
			defer func() {
				cancel()
				if consumed {
					return
				}
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Error("watch did not stop")
				}
			}()

			result := make(chan error, 1)
			go func() { result <- impl.AddPath(target) }()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("AddPath never reached the platform mount")
			}

			if trigger == "close" {
				impl.Close()
			} else {
				cancel()
			}

			close(release)
			err := <-result
			require.ErrorContains(t, err, "not running", "a mount completing after shutdown must fail")
			require.NotContains(t, impl.Paths(), target, "rolled-back path must not remain in Paths()")
			select {
			case stopErr := <-done:
				consumed = true
				require.NoError(t, stopErr)
			case <-time.After(10 * time.Second):
				t.Fatal("Watch did not return")
			}
			require.False(t, impl.IsRunning())
		})
	}
}

func mustAbs(t *testing.T, path string) string {
	t.Helper()
	abs, err := filepath.Abs(path)
	require.NoError(t, err)
	return abs
}

// TestCloseDrainsPendingAggregatedEvents verifies that Close flushes events
// that are still aggregated when shutdown starts, that Watch returns afterwards,
// and that IsRunning becomes false with runtime mutations rejected.
func TestCloseDrainsPendingAggregatedEvents(t *testing.T) {
	root := canonicalTempDir(t)
	ready := make(chan struct{})
	w, err := New(WithPath(root), WithReadyChannel(ready), WithCooldown(400*time.Millisecond), WithSeverity(SeverityNone))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.Watch(ctx) }()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not become ready")
	}

	file := filepath.Join(root, "pending.txt")
	require.NoError(t, os.WriteFile(file, []byte("data"), 0o600))
	// The raw event must be aggregated but not yet delivered: less than the 400ms cooldown.
	time.Sleep(100 * time.Millisecond)

	w.Close()

	var got []WatchEvent
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case ev, open := <-w.Events():
			if !open {
				goto drained
			}
			got = append(got, ev)
		case <-deadline.C:
			t.Fatal("timed out draining events after Close")
		}
	}
drained:
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Watch did not return after Close")
	}
	require.False(t, w.IsRunning())
	found := false
	for _, ev := range got {
		if ev.Path == file {
			found = true
		}
	}
	require.True(t, found, "aggregated event was lost on shutdown: %v", got)
	require.Error(t, w.AddPath(t.TempDir()))
	require.Error(t, w.DropPath(root))
}

// TestContextCancelDrainsBeforeWatchReturns mirrors the Close case using
// context cancellation, the other documented shutdown trigger.
func TestContextCancelDrainsBeforeWatchReturns(t *testing.T) {
	root := canonicalTempDir(t)
	ready := make(chan struct{})
	w, err := New(WithPath(root), WithReadyChannel(ready), WithCooldown(400*time.Millisecond), WithSeverity(SeverityNone))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Watch(ctx) }()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("watcher did not become ready")
	}

	file := filepath.Join(root, "pending-cancel.txt")
	require.NoError(t, os.WriteFile(file, []byte("data"), 0o600))
	time.Sleep(100 * time.Millisecond)
	cancel()

	var got []WatchEvent
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		select {
		case ev, open := <-w.Events():
			if !open {
				goto drained
			}
			got = append(got, ev)
		case <-timer.C:
			t.Fatal("timed out draining events after cancel")
		}
	}
drained:
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Watch did not return after cancel")
	}
	require.False(t, w.IsRunning())
	found := false
	for _, ev := range got {
		if ev.Path == file {
			found = true
		}
	}
	require.True(t, found, "aggregated event was lost on cancel: %v", got)
}
