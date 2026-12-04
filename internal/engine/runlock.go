package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ErrRunBusy is returned by TryAcquireRunLock when another execution holds the
// run-directory lock. RunPhase waits for the lock instead, honoring ctx.
var ErrRunBusy = errors.New("run directory is already in use by another trajan execution")

const runLockName = ".trajan-lock"

// runLocks serializes acquisition inside one process: an OS byte-range lock
// taken on separate handles does not give deterministic mutual exclusion between
// two goroutines in every runtime/platform combination. Keyed by absolute dir.
var (
	runLocksMu sync.Mutex
	runLocks   = map[string]*sync.Mutex{}
)

func processRunLock(runDir string) *sync.Mutex {
	abs, err := filepath.Abs(runDir)
	if err != nil {
		abs = runDir
	}
	runLocksMu.Lock()
	defer runLocksMu.Unlock()
	mu, ok := runLocks[abs]
	if !ok {
		mu = &sync.Mutex{}
		runLocks[abs] = mu
	}
	return mu
}

// RunLock is the exclusive claim on a run directory. The OS lock is released by
// the kernel if the process dies, so a crashed execution never leaves a stale
// lock behind.
type RunLock struct {
	file *os.File
	pmu  *sync.Mutex
}

func RunLockPath(runDir string) string { return filepath.Join(runDir, runLockName) }

// TryAcquireRunLock claims the directory immediately or returns ErrRunBusy.
func TryAcquireRunLock(runDir string) (*RunLock, error) {
	pmu := processRunLock(runDir)
	if !pmu.TryLock() {
		return nil, ErrRunBusy
	}
	f, err := openRunLockFile(runDir)
	if err != nil {
		pmu.Unlock()
		return nil, err
	}
	if err := tryLockRunFile(f); err != nil {
		_ = f.Close()
		pmu.Unlock()
		if errors.Is(err, errRunLockHeld) {
			return nil, ErrRunBusy
		}
		return nil, err
	}
	return &RunLock{file: f, pmu: pmu}, nil
}

// AcquireRunLock waits for the directory lock until it is granted or ctx ends.
// The polling retry is portable across Windows and Unix and stays cancellable.
func AcquireRunLock(ctx context.Context, runDir string) (*RunLock, error) {
	pmu := processRunLock(runDir)
	if err := lockProcessMutex(ctx, pmu); err != nil {
		return nil, err
	}
	f, err := openRunLockFile(runDir)
	if err != nil {
		pmu.Unlock()
		return nil, err
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := tryLockRunFile(f); err == nil {
			return &RunLock{file: f, pmu: pmu}, nil
		} else if !errors.Is(err, errRunLockHeld) {
			_ = f.Close()
			pmu.Unlock()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			pmu.Unlock()
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func lockProcessMutex(ctx context.Context, mu *sync.Mutex) error {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if mu.TryLock() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func openRunLockFile(runDir string) (*os.File, error) {
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(RunLockPath(runDir), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	// The locked byte range must exist.
	if info, err := f.Stat(); err == nil && info.Size() == 0 {
		if _, err := f.WriteAt([]byte{0}, 0); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return f, nil
}

func (l *RunLock) Release() error {
	var unlockErr error
	if l.file != nil {
		unlockErr = unlockRunFile(l.file)
		_ = l.file.Close()
	}
	if l.pmu != nil {
		l.pmu.Unlock()
	}
	return unlockErr
}
