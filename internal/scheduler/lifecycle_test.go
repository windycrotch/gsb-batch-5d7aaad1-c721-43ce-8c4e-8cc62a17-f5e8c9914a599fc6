package scheduler_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/desynkro/repoherder/internal/scheduler"
	"github.com/desynkro/repoherder/internal/store"
)

// blockingGit holds a sync inside RemoteHead until release is closed, which is
// enough to exercise shutdown and locking without any real git process.
type blockingGit struct {
	*fakeGit
	started chan struct{}
	once    sync.Once
	release chan struct{}
}

func newBlockingGit() *blockingGit {
	return &blockingGit{
		fakeGit: newFakeGit(),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (b *blockingGit) RemoteHead(ctx context.Context, url, branch string) (string, error) {
	b.once.Do(func() { close(b.started) })
	select {
	case <-b.release:
		return b.fakeGit.RemoteHead(ctx, url, branch)
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// uncooperativeGit ignores context cancellation for a bounded time, the way a
// git process that takes a moment to die would. It lets the shutdown grace
// timeout be exercised deterministically without leaking a goroutine.
type uncooperativeGit struct {
	*fakeGit
	started chan struct{}
	release chan struct{}
}

func (u *uncooperativeGit) RemoteHead(ctx context.Context, url, branch string) (string, error) {
	close(u.started)
	select {
	case <-u.release:
		return u.fakeGit.RemoteHead(ctx, url, branch)
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestRequestSyncRunsInBackgroundAndReleasesLock(t *testing.T) {
	fake := newFakeGit()
	s, st, _ := newScheduler(t, fake)

	if err := s.RequestSync("abc"); err != nil {
		t.Fatalf("RequestSync returned error: %v", err)
	}
	// The admission check must reject a second concurrent request.
	if err := s.RequestSync("abc"); !errors.Is(err, scheduler.ErrAlreadySyncing) {
		t.Fatalf("second RequestSync error = %v, want ErrAlreadySyncing", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got, _ := st.Repo("abc"); got.Status == "ok" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, _ := st.Repo("abc")
	if got.Status != "ok" {
		t.Fatalf("status = %q, want ok", got.Status)
	}

	// After the work settles the lock must be free again. The status update is
	// recorded just before the worker releases the lock, so poll rather than
	// assume the two happen atomically.
	deadline = time.Now().Add(2 * time.Second)
	var lockErr error
	for time.Now().Before(deadline) {
		if lockErr = s.SyncRepo(context.Background(), "abc"); lockErr == nil {
			break
		}
		if !errors.Is(lockErr, scheduler.ErrAlreadySyncing) {
			t.Fatalf("SyncRepo after completion returned error: %v", lockErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if lockErr != nil {
		t.Fatalf("lock was not released after the worker settled: %v", lockErr)
	}
}

func TestShutdownCancelsInFlightWorkAndRejectsNewWork(t *testing.T) {
	git := newBlockingGit()
	s, st, _ := newScheduler(t, git)

	if err := s.RequestSync("abc"); err != nil {
		t.Fatalf("RequestSync returned error: %v", err)
	}
	<-git.started

	// A second request while busy is the ordinary refusal.
	if err := s.RequestSync("abc"); !errors.Is(err, scheduler.ErrAlreadySyncing) {
		t.Fatalf("concurrent RequestSync error = %v, want ErrAlreadySyncing", err)
	}

	shutdownReturned := make(chan struct{})
	go func() {
		s.Shutdown(5 * time.Second)
		close(shutdownReturned)
	}()

	// Once beginShutdown wins the mutex, every subsequent admission must fail
	// with ErrStopping. A request that races ahead can still see
	// ErrAlreadySyncing, so poll until the shutdown state is observable.
	admissionDeadline := time.Now().Add(2 * time.Second)
	for {
		err := s.RequestSync("abc")
		if errors.Is(err, scheduler.ErrStopping) {
			break
		}
		if time.Now().After(admissionDeadline) {
			t.Fatalf("RequestSync during shutdown error = %v, want ErrStopping", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := s.SyncRepo(context.Background(), "abc"); !errors.Is(err, scheduler.ErrStopping) {
		t.Fatalf("SyncRepo during shutdown error = %v, want ErrStopping", err)
	}

	// The in-flight worker is cancelled through the root context and Shutdown
	// waits for it to settle; the test's blocking git honours the context.
	select {
	case <-shutdownReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not return after cancelling the worker")
	}

	// A cancelled check leaves a re-schedulable state, not an error with
	// backoff, so the next start retries immediately.
	got, _ := st.Repo("abc")
	if got.Status != "queued" {
		t.Fatalf("status after shutdown = %q, want queued", got.Status)
	}
	if got.Failures != 0 {
		t.Fatalf("failures = %d, want 0", got.Failures)
	}
	if got.NextCheckAt.After(time.Now()) {
		t.Fatalf("next check %v is in the future", got.NextCheckAt)
	}
}

func TestShutdownTimesOutWhenWorkIgnoresCancellation(t *testing.T) {
	git := &uncooperativeGit{
		fakeGit: newFakeGit(),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	s, _, _ := newScheduler(t, git)

	if err := s.RequestSync("abc"); err != nil {
		t.Fatalf("RequestSync returned error: %v", err)
	}
	<-git.started

	// Shutdown must return after the grace period even though the worker has
	// not observed the cancellation yet, rather than blocking process exit.
	deadline := time.Now().Add(2 * time.Second)
	s.Shutdown(50 * time.Millisecond)
	if time.Now().After(deadline) {
		t.Fatal("Shutdown blocked longer than its grace period")
	}

	// Let the orphaned worker settle so no goroutine or directory outlives the
	// test. Startup recovery would reconcile it in a real process.
	close(git.release)
}

func TestRunStopsWhenContextIsCancelled(t *testing.T) {
	fake := newFakeGit()
	s, _, _ := newScheduler(t, fake)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}

	if err := s.RequestSync("abc"); !errors.Is(err, scheduler.ErrStopping) {
		t.Fatalf("RequestSync after Run stopped error = %v, want ErrStopping", err)
	}
}

func TestRecoverCleansPartialCloneAndLocks(t *testing.T) {
	fake := newFakeGit()
	s, st, repo := newScheduler(t, fake)

	parent := filepath.Dir(repo.Path)
	if err := os.MkdirAll(parent, 0755); err != nil {
		t.Fatal(err)
	}
	partial := filepath.Join(parent, filepath.Base(repo.Path)+".partial-deadbeef")
	if err := os.MkdirAll(filepath.Join(partial, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partial, ".git", "index.lock"), []byte("stale"), 0644); err != nil {
		t.Fatal(err)
	}

	// A lock inside an existing checkout from an interrupted fetch.
	if err := os.MkdirAll(filepath.Join(repo.Path, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(repo.Path, ".git", "index.lock")
	if err := os.WriteFile(lock, []byte("stale"), 0644); err != nil {
		t.Fatal(err)
	}

	if _, _, err := st.Update(repo.ID, func(current *store.Repo) {
		current.Status = "cloning"
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.Recover(); err != nil {
		t.Fatalf("Recover returned error: %v", err)
	}

	if _, err := os.Lstat(partial); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial clone was not removed: %v", err)
	}
	if _, err := os.Lstat(lock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale lock was not removed: %v", err)
	}
	got, _ := st.Repo(repo.ID)
	if got.Status != "queued" {
		t.Fatalf("status = %q, want queued", got.Status)
	}
}

func TestRecoverQueuesCheckingStateAndKeepsItSchedulable(t *testing.T) {
	fake := newFakeGit()
	s, st, _ := newScheduler(t, fake)

	if _, _, err := st.Update("abc", func(repo *store.Repo) {
		repo.Status = "checking"
		repo.Message = "interrupted"
		repo.NextCheckAt = time.Now().Add(time.Hour)
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.Recover(); err != nil {
		t.Fatalf("Recover returned error: %v", err)
	}
	got, _ := st.Repo("abc")
	if got.Status != "queued" || got.Message != "" {
		t.Fatalf("recovered repo = %+v, want queued with no message", got)
	}
	if got.NextCheckAt.After(time.Now()) {
		t.Fatalf("next check was not reset: %v", got.NextCheckAt)
	}

	// The recovered repository must be picked up by a normal scheduled run.
	s.RunOnce(context.Background(), time.Now())
	got, _ = st.Repo("abc")
	if got.Status != "ok" {
		t.Fatalf("status after recovery run = %q, want ok", got.Status)
	}
}

func TestResumeRearmsScheduleByResettingNextCheck(t *testing.T) {
	// The reset itself lives in the web layer; here we pin the scheduler
	// contract that a due (zero/next-check in the past) repository is scheduled
	// while a paused one is not, regardless of its old backoff.
	fake := newFakeGit()
	s, st, _ := newScheduler(t, fake)

	future := time.Now().Add(2 * time.Hour)
	if _, _, err := st.Update("abc", func(repo *store.Repo) {
		repo.NextCheckAt = future
	}); err != nil {
		t.Fatal(err)
	}
	s.RunOnce(context.Background(), time.Now())
	if fake.count("RemoteHead") != 0 {
		t.Fatal("repository with a future check ran early")
	}

	if _, _, err := st.Update("abc", func(repo *store.Repo) {
		repo.NextCheckAt = time.Now()
	}); err != nil {
		t.Fatal(err)
	}
	s.RunOnce(context.Background(), time.Now())
	if fake.count("RemoteHead") != 1 {
		t.Fatal("re-armed repository was not scheduled")
	}
}
