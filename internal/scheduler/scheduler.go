// Package scheduler keeps local checkouts in sync with their remotes. It is
// deliberately conservative: a dirty or diverged checkout is reported and left
// alone rather than overwritten.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/desynkro/repoherder/internal/gitops"
	"github.com/desynkro/repoherder/internal/store"
)

// ErrAlreadySyncing is returned when an operation arrives while the same
// repository is already being worked on. Callers treat it as an explicit
// refusal rather than a failure.
var ErrAlreadySyncing = errors.New("repository is already syncing")

// ErrStopping is returned when work is requested after the scheduler began its
// shutdown. The request never starts, so a terminating process cannot spawn a
// new clone it would have to abandon.
var ErrStopping = errors.New("scheduler is stopping")

// Git is the subset of gitops.Runner used by the scheduler. Keeping it small
// makes the update rules testable without touching the network.
type Git interface {
	DefaultBranch(ctx context.Context, url string) (string, error)
	RemoteHead(ctx context.Context, url, branch string) (string, error)
	Clone(ctx context.Context, url, branch, dest string) (string, error)
	HeadInfo(ctx context.Context, path string) (string, time.Time, error)
	CurrentBranch(ctx context.Context, path string) (string, error)
	IsClean(ctx context.Context, path string) (bool, error)
	Fetch(ctx context.Context, path string) error
	FastForward(ctx context.Context, path, branch string) error
	IsWorkTree(path string) bool
}

// Scheduler runs periodic checks and owns the per-repository in-flight locks.
// All git work it starts is tracked by tasks and bound to its root context, so
// a graceful shutdown can wait for it or cancel it cleanly.
type Scheduler struct {
	store         *store.Store
	git           Git
	interval      time.Duration
	timeout       time.Duration
	maxConcurrent int
	logger        *slog.Logger
	sem           chan struct{}

	mu      sync.Mutex
	running map[string]bool

	// root is cancelled by Shutdown (or when Run's context ends). Every git
	// operation started by the scheduler derives from it.
	root    context.Context
	cancel  context.CancelFunc
	tasks   sync.WaitGroup
	stopped bool
}

// New creates a scheduler. Intervals below zero fall back to 15 minutes and a
// non-positive concurrency falls back to one worker.
func New(st *store.Store, git Git, interval, timeout time.Duration, maxConcurrent int, logger *slog.Logger) *Scheduler {
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	if maxConcurrent <= 0 {
		maxConcurrent = 1
	}
	if logger == nil {
		logger = slog.Default()
	}
	root, cancel := context.WithCancel(context.Background())
	return &Scheduler{
		store:         st,
		git:           git,
		interval:      interval,
		timeout:       timeout,
		maxConcurrent: maxConcurrent,
		logger:        logger,
		sem:           make(chan struct{}, maxConcurrent),
		running:       make(map[string]bool),
		root:          root,
		cancel:        cancel,
	}
}

// Recover clears statuses that can only be left behind by a process that died
// in the middle of a sync, and removes the on-disk debris of the interrupted
// git process. No clone may still be running when it is called.
func (s *Scheduler) Recover() error {
	now := time.Now().UTC()
	for _, repo := range s.store.Repos() {
		if repo.Status == "checking" || repo.Status == "cloning" {
			// A killed fetch/merge leaves git lock files behind; a killed
			// clone leaves a *.partial-* directory. Both would make the next
			// attempt fail for the wrong reason, so remove them first.
			s.cleanInterruptedWork(repo)

			if err := s.update(repo.ID, func(current *store.Repo) {
				current.Status = "queued"
				current.Message = ""
				current.NextCheckAt = now
			}); err != nil {
				return err
			}
		}

		// Older state files did not store the commit time. Read it from the
		// existing checkout once so the dashboard has a value immediately
		// after an upgrade.
		if repo.LastCommitAt.IsZero() && s.git.IsWorkTree(repo.Path) {
			head, commitAt, err := s.git.HeadInfo(context.Background(), repo.Path)
			if err != nil {
				s.logger.Warn("backfill commit time", "repo", repo.ID, "error", err)
				continue
			}
			if err := s.update(repo.ID, func(current *store.Repo) {
				if current.LastCommitAt.IsZero() {
					current.LastCommitAt = commitAt
				}
				if current.LastCommit == "" {
					current.LastCommit = head
				}
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// cleanInterruptedWork removes the debris a process killed mid-git can leave:
// the temporary clone directory and stale git lock files. The replacement
// backup (if any) is deliberately kept so the next clone attempt can still
// restore it on failure.
func (s *Scheduler) cleanInterruptedWork(repo store.Repo) {
	parent := filepath.Dir(repo.Path)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	prefix := filepath.Base(repo.Path) + ".partial-"
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			if err := os.RemoveAll(filepath.Join(parent, entry.Name())); err != nil {
				s.logger.Warn("remove interrupted clone", "repo", repo.ID, "path", entry.Name(), "error", err)
			}
		}
	}

	// Lock files only exist while a git process holds them. Recover runs at
	// startup before any git process starts, so every lock in this checkout is
	// stale.
	for _, lock := range []string{
		filepath.Join(repo.Path, ".git", "index.lock"),
		filepath.Join(repo.Path, ".git", "HEAD.lock"),
		filepath.Join(repo.Path, ".git", "config.lock"),
	} {
		if err := os.Remove(lock); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.logger.Warn("remove stale git lock", "repo", repo.ID, "path", lock, "error", err)
		}
	}
}

// Run checks everything due at startup, then wakes up every 30 seconds. The
// actual interval is stored per repository, so a slow tick never skips work.
// It returns when ctx is cancelled and every worker it started has settled.
func (s *Scheduler) Run(ctx context.Context) {
	// Marking the scheduler stopping when the caller's context ends closes the
	// admission window deterministically: a request that arrives as Run exits
	// is refused instead of starting work on a scheduler that will never tick
	// again. Shutdown is then just a wait on already-tracked workers.
	stopBinding := context.AfterFunc(ctx, s.beginShutdown)
	defer stopBinding()

	s.RunOnce(ctx, time.Now().UTC())

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.beginShutdown()
			return
		case <-s.root.Done():
			return
		case <-ticker.C:
			s.RunOnce(ctx, time.Now().UTC())
		}
	}
}

// RunOnce processes every repository whose next check is due. It waits for the
// workers to finish so callers and tests see a settled state.
func (s *Scheduler) RunOnce(ctx context.Context, now time.Time) {
	now = now.UTC()

	s.mu.Lock()
	stopping := s.stopped
	s.mu.Unlock()
	if stopping || ctx.Err() != nil {
		return
	}

	var due []store.Repo
	for _, repo := range s.store.Repos() {
		if repo.Paused {
			continue
		}
		if repo.NextCheckAt.IsZero() || !repo.NextCheckAt.After(now) {
			due = append(due, repo)
		}
	}

	var workers sync.WaitGroup
	for _, repo := range due {
		workers.Add(1)
		s.tasks.Add(1)
		go func(id string) {
			defer workers.Done()
			defer s.tasks.Done()
			if err := s.syncRepo(ctx, id, now); err != nil &&
				!errors.Is(err, ErrAlreadySyncing) &&
				!errors.Is(err, context.Canceled) &&
				!errors.Is(err, ErrStopping) {
				s.logger.Warn("repository sync failed", "repo", id, "error", err)
			}
		}(repo.ID)
	}
	workers.Wait()
}

// SyncRepo runs one check immediately and blocks until it finishes. It still
// respects the per-repository lock, so a manual click cannot race the
// scheduler. Background callers that only need to enqueue work use
// RequestSync.
func (s *Scheduler) SyncRepo(ctx context.Context, id string) error {
	return s.syncRepo(ctx, id, time.Now().UTC())
}

// RequestSync starts one check in the background. It performs the same
// admission checks up front: a repository already being worked on returns
// ErrAlreadySyncing, and a scheduler that is shutting down returns
// ErrStopping. The work itself runs under the scheduler's root context and is
// tracked, so Shutdown can wait for it.
func (s *Scheduler) RequestSync(id string) error {
	s.mu.Lock()
	if s.stopped || s.root.Err() != nil {
		s.mu.Unlock()
		return ErrStopping
	}
	if s.running[id] {
		s.mu.Unlock()
		return ErrAlreadySyncing
	}
	s.running[id] = true
	s.tasks.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.tasks.Done()
		defer s.releaseLock(id)
		if err := s.runLockedSync(s.root, id, time.Now().UTC()); err != nil &&
			!errors.Is(err, context.Canceled) &&
			!errors.Is(err, ErrStopping) {
			s.logger.Warn("repository sync failed", "repo", id, "error", err)
		}
	}()
	return nil
}

// beginShutdown flips the admission flag and cancels the root context exactly
// once. It is safe to call from Run's context binding, from Shutdown and from
// an HTTP server failure path.
func (s *Scheduler) beginShutdown() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	s.stopped = true
	s.cancel()
}

// Shutdown tells the scheduler to stop accepting work, cancels every in-flight
// git operation and waits for the workers to settle. A cancelled git process
// leaves either a valid checkout (an interrupted fetch/merge changes nothing
// visible) or a removable partial clone (an interrupted clone never renames
// into place). Recover clears the remainder at the next startup.
func (s *Scheduler) Shutdown(timeout time.Duration) {
	s.beginShutdown()

	done := make(chan struct{})
	go func() {
		s.tasks.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		s.logger.Warn("shutdown timed out waiting for repository operations")
	}
}

// WithRepoLock runs fn while holding the per-repository lock. Operations that
// move or replace a checkout use it so a scheduled sync cannot run at the same
// time. Work that arrives during fn sees ErrAlreadySyncing and backs off.
func (s *Scheduler) WithRepoLock(id string, fn func() error) error {
	s.mu.Lock()
	if s.stopped || s.root.Err() != nil {
		s.mu.Unlock()
		return ErrStopping
	}
	if s.running[id] {
		s.mu.Unlock()
		return ErrAlreadySyncing
	}
	s.running[id] = true
	s.mu.Unlock()
	defer s.releaseLock(id)
	return fn()
}

func (s *Scheduler) releaseLock(id string) {
	s.mu.Lock()
	delete(s.running, id)
	s.mu.Unlock()
}

func (s *Scheduler) syncRepo(ctx context.Context, id string, now time.Time) error {
	s.mu.Lock()
	if s.stopped || s.root.Err() != nil {
		s.mu.Unlock()
		return ErrStopping
	}
	if s.running[id] {
		s.mu.Unlock()
		return ErrAlreadySyncing
	}
	s.running[id] = true
	s.mu.Unlock()
	defer s.releaseLock(id)

	return s.runLockedSync(ctx, id, now)
}

// runLockedSync contains the work performed while the per-repository lock is
// held. Callers must have marked the repository running.
func (s *Scheduler) runLockedSync(ctx context.Context, id string, now time.Time) (err error) {
	// A panic inside a git helper must release the lock and leave the
	// repository in an explainable state instead of killing the process.
	defer func() {
		if recovered := recover(); recovered != nil {
			s.logger.Error("repository sync panicked", "repo", id, "panic", recovered)
			_ = s.update(id, func(current *store.Repo) {
				current.Status = "error"
				current.Message = truncate(fmt.Sprintf("internal error: %v", recovered), 500)
			})
			err = fmt.Errorf("repository sync panicked: %v", recovered)
		}
	}()

	// The scheduler's shutdown cancels root even when the caller passed a
	// detached context (for example a manual sync started from the web layer).
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopBinding := context.AfterFunc(s.root, cancel)
	defer stopBinding()

	if s.timeout > 0 {
		var cancelTimeout context.CancelFunc
		ctx, cancelTimeout = context.WithTimeout(ctx, s.timeout)
		defer cancelTimeout()
	}

	// The worker limit applies to scheduled and manual syncs alike. Acquiring
	// it after the per-repository lock means a duplicate manual click gets
	// ErrAlreadySyncing immediately instead of waiting for a worker slot.
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	repo, ok := s.store.Repo(id)
	if !ok {
		return fmt.Errorf("repository %s is no longer tracked", id)
	}

	if !s.git.IsWorkTree(repo.Path) {
		return s.clone(ctx, repo, now)
	}
	if repo.ReplaceBackup != "" {
		// A previous run cloned successfully but stopped before recording it.
		if err := s.discardReplaceBackup(repo); err != nil {
			s.logger.Warn("remove replaced checkout", "repo", repo.ID, "path", repo.ReplaceBackup, "error", err)
		}
		if err := s.update(repo.ID, func(current *store.Repo) {
			current.ReplaceBackup = ""
			current.ReplaceKeep = false
		}); err != nil {
			return err
		}
	}
	return s.updateCheckout(ctx, repo, now)
}

func (s *Scheduler) clone(ctx context.Context, repo store.Repo, now time.Time) error {
	if err := s.setStatus(repo.ID, "cloning", "", now); err != nil {
		return err
	}

	branch := repo.Branch
	if branch == "" {
		resolved, err := s.git.DefaultBranch(ctx, repo.URL)
		if err != nil {
			return s.failClone(repo, now, err)
		}
		branch = resolved
	}

	if _, err := s.git.Clone(ctx, repo.URL, branch, repo.Path); err != nil {
		return s.failClone(repo, now, err)
	}
	head, commitAt, err := s.git.HeadInfo(ctx, repo.Path)
	if err != nil {
		return s.failClone(repo, now, err)
	}

	if err := s.discardReplaceBackup(repo); err != nil {
		s.logger.Warn("remove replaced checkout", "repo", repo.ID, "path", repo.ReplaceBackup, "error", err)
	}

	return s.update(repo.ID, func(current *store.Repo) {
		current.Branch = branch
		current.Status = "ok"
		current.Message = ""
		current.LastCommit = head
		current.LastCommitAt = commitAt
		current.LastCheckedAt = now
		current.LastUpdatedAt = now
		current.Failures = 0
		current.NextCheckAt = now.Add(s.interval)
		current.ReplaceBackup = ""
		current.ReplaceKeep = false
	})
}

// failClone marks a first checkout as failed. If the repository is replacing an
// existing folder, the old folder is moved back so the user is not left without
// either copy.
func (s *Scheduler) failClone(repo store.Repo, now time.Time, cause error) error {
	message := cause
	if repo.ReplaceBackup != "" {
		if err := s.restoreReplaceBackup(repo); err != nil {
			s.logger.Error("restore replaced checkout", "repo", repo.ID, "path", repo.ReplaceBackup, "error", err)
			message = fmt.Errorf("%w; the previous folder is still at %s", cause, repo.ReplaceBackup)
		} else {
			message = fmt.Errorf("%w; the previous folder was restored", cause)
		}
		if err := s.update(repo.ID, func(current *store.Repo) {
			current.ReplaceBackup = ""
			current.ReplaceKeep = false
		}); err != nil {
			return err
		}
	}
	return s.fail(repo, now, "error", message)
}

// replaceBackupPath reports whether path is the backup created for this
// repository, so a corrupted state file cannot point the cleanup elsewhere.
func replaceBackupPath(repo store.Repo) bool {
	if repo.ReplaceBackup == "" {
		return false
	}
	return strings.HasPrefix(repo.ReplaceBackup, repo.Path+".bak") ||
		strings.HasPrefix(repo.ReplaceBackup, repo.Path+".replaced-")
}

func (s *Scheduler) restoreReplaceBackup(repo store.Repo) error {
	if !replaceBackupPath(repo) {
		return fmt.Errorf("refusing to restore unexpected backup path")
	}
	// Move the live path aside first instead of deleting it: if the final
	// rename fails, neither directory is lost and the incident is visible on
	// disk rather than as a missing checkout.
	if _, err := os.Lstat(repo.Path); err == nil {
		trash := repo.Path + ".abandoned-" + filepath.Base(repo.ReplaceBackup)
		if renameErr := os.Rename(repo.Path, trash); renameErr != nil {
			return renameErr
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(repo.ReplaceBackup, repo.Path); err != nil {
		return err
	}
	return nil
}

func (s *Scheduler) discardReplaceBackup(repo store.Repo) error {
	if !replaceBackupPath(repo) || repo.ReplaceKeep {
		return nil
	}
	return os.RemoveAll(repo.ReplaceBackup)
}

func (s *Scheduler) updateCheckout(ctx context.Context, repo store.Repo, now time.Time) error {
	if err := s.setStatus(repo.ID, "checking", "", now); err != nil {
		return err
	}

	branch := repo.Branch
	if branch == "" {
		resolved, err := s.git.DefaultBranch(ctx, repo.URL)
		if err != nil {
			return s.fail(repo, now, "error", err)
		}
		branch = resolved
	}

	remoteHead, err := s.git.RemoteHead(ctx, repo.URL, branch)
	if err != nil {
		if errors.Is(err, gitops.ErrBranchMissing) {
			return s.fail(repo, now, "error", err)
		}
		return s.fail(repo, now, "unreachable", err)
	}

	localHead, commitAt, err := s.git.HeadInfo(ctx, repo.Path)
	if err != nil {
		return s.fail(repo, now, "error", err)
	}
	if remoteHead == localHead {
		return s.record(repo, branch, localHead, commitAt, now, "ok", "")
	}

	clean, err := s.git.IsClean(ctx, repo.Path)
	if err != nil {
		return s.fail(repo, now, "error", err)
	}
	if !clean {
		if err := s.git.Fetch(ctx, repo.Path); err != nil {
			return s.fail(repo, now, "error", err)
		}
		return s.record(repo, branch, localHead, commitAt, now, "dirty", "local changes; fetched only")
	}

	if err := s.git.Fetch(ctx, repo.Path); err != nil {
		return s.fail(repo, now, "error", err)
	}
	if err := s.git.FastForward(ctx, repo.Path, branch); err != nil {
		// A refused fast-forward is not a transient network error. Keep the
		// checkout exactly as it is and wait for a person to resolve it.
		return s.record(repo, branch, localHead, commitAt, now, "diverged", "fast-forward refused; resolve manually")
	}

	head, commitAt, err := s.git.HeadInfo(ctx, repo.Path)
	if err != nil {
		return s.fail(repo, now, "error", err)
	}
	if head != remoteHead {
		// The fast-forward was a no-op because the local branch has commits
		// the remote does not. That is also a divergence the repair action
		// can resolve, with a backup.
		return s.record(repo, branch, head, commitAt, now, "diverged", "local commits are not on the remote; use repair to match")
	}
	return s.update(repo.ID, func(current *store.Repo) {
		current.Branch = branch
		current.Status = "updated"
		current.Message = ""
		current.LastCommit = head
		current.LastCommitAt = commitAt
		current.LastCheckedAt = now
		current.LastUpdatedAt = now
		current.Failures = 0
		current.NextCheckAt = now.Add(s.interval)
	})
}

func (s *Scheduler) setStatus(id, status, message string, now time.Time) error {
	return s.update(id, func(repo *store.Repo) {
		repo.Status = status
		repo.Message = message
		repo.LastCheckedAt = now
		repo.NextCheckAt = now.Add(s.interval)
	})
}

func (s *Scheduler) record(repo store.Repo, branch, head string, commitAt, now time.Time, status, message string) error {
	return s.update(repo.ID, func(current *store.Repo) {
		current.Branch = branch
		current.Status = status
		current.Message = message
		current.LastCommit = head
		current.LastCommitAt = commitAt
		current.LastCheckedAt = now
		current.Failures = 0
		current.NextCheckAt = now.Add(s.interval)
	})
}

func (s *Scheduler) fail(repo store.Repo, now time.Time, status string, cause error) error {
	if s.root.Err() != nil {
		// The scheduler is shutting down and cancelled the git process. That is
		// not a repository failure: leave an explainable, immediately
		// re-schedulable state instead of an "error" with a backoff. Startup
		// recovery reconciles any directory debris the cancellation leaves.
		_ = s.update(repo.ID, func(current *store.Repo) {
			current.Status = "queued"
			current.Message = ""
			current.LastCheckedAt = now
			current.NextCheckAt = now
		})
		return cause
	}

	failures := repo.Failures + 1
	message := truncate(cause.Error(), 500)

	updateErr := s.update(repo.ID, func(current *store.Repo) {
		current.Status = status
		current.Message = message
		current.LastCheckedAt = now
		current.Failures = failures
		current.NextCheckAt = now.Add(s.backoff(failures))
	})
	if updateErr != nil {
		return updateErr
	}
	return cause
}

func (s *Scheduler) update(id string, fn func(*store.Repo)) error {
	_, ok, err := s.store.Update(id, fn)
	if err != nil {
		return err
	}
	if !ok {
		// The repository was removed while a sync was running. There is
		// nothing to record and nothing to clean up on disk.
		return nil
	}
	return nil
}

func (s *Scheduler) backoff(failures int) time.Duration {
	// One hour is the ceiling for short intervals. A longer configured
	// interval is already slower than that, so it must never be shortened.
	ceiling := time.Hour
	if s.interval > ceiling {
		ceiling = s.interval
	}
	duration := s.interval
	for i := 1; i < failures; i++ {
		if duration >= ceiling {
			break
		}
		duration *= 2
	}
	if duration > ceiling {
		duration = ceiling
	}
	return duration
}

func truncate(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "..."
}
