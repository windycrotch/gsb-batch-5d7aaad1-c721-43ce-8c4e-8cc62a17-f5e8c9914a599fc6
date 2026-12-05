package scheduler_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/desynkro/repoherder/internal/gitops"
	"github.com/desynkro/repoherder/internal/scheduler"
	"github.com/desynkro/repoherder/internal/store"
)

type fakeGit struct {
	mu sync.Mutex

	defaultBranch  string
	remoteHead     string
	localHead      string
	localCommitAt  time.Time
	remoteCommitAt time.Time
	clean          bool
	workTree       bool

	remoteErr error
	fetchErr  error
	ffErr     error
	ffNoop    bool
	cloneErr  error

	entered chan struct{}
	block   chan struct{}

	calls map[string]int
}

func newFakeGit() *fakeGit {
	commitAt := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	return &fakeGit{
		defaultBranch:  "main",
		remoteHead:     "same",
		localHead:      "same",
		localCommitAt:  commitAt,
		remoteCommitAt: commitAt.Add(time.Hour),
		clean:          true,
		workTree:       true,
		calls:          make(map[string]int),
	}
}

func (f *fakeGit) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[name]
}

func (f *fakeGit) record(name string) {
	f.mu.Lock()
	f.calls[name]++
	f.mu.Unlock()
}

func (f *fakeGit) DefaultBranch(context.Context, string) (string, error) {
	f.record("DefaultBranch")
	return f.defaultBranch, nil
}

func (f *fakeGit) RemoteHead(context.Context, string, string) (string, error) {
	f.record("RemoteHead")
	if f.entered != nil {
		close(f.entered)
		<-f.block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.remoteHead, f.remoteErr
}

func (f *fakeGit) Clone(context.Context, string, string, string) (string, error) {
	f.record("Clone")
	if f.cloneErr != nil {
		return "", f.cloneErr
	}
	f.mu.Lock()
	f.workTree = true
	f.localHead = f.remoteHead
	f.localCommitAt = f.remoteCommitAt
	head := f.localHead
	f.mu.Unlock()
	return head, nil
}

func (f *fakeGit) HeadInfo(context.Context, string) (string, time.Time, error) {
	f.record("HeadInfo")
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.localHead, f.localCommitAt, nil
}

func (f *fakeGit) CurrentBranch(context.Context, string) (string, error) {
	f.record("CurrentBranch")
	return "main", nil
}

func (f *fakeGit) IsClean(context.Context, string) (bool, error) {
	f.record("IsClean")
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clean, nil
}

func (f *fakeGit) Fetch(context.Context, string) error {
	f.record("Fetch")
	return f.fetchErr
}

func (f *fakeGit) FastForward(context.Context, string, string) error {
	f.record("FastForward")
	if f.ffErr != nil {
		return f.ffErr
	}
	if f.ffNoop {
		return nil
	}
	f.mu.Lock()
	f.localHead = f.remoteHead
	f.localCommitAt = f.remoteCommitAt
	f.mu.Unlock()
	return nil
}

func (f *fakeGit) IsWorkTree(string) bool {
	f.record("IsWorkTree")
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.workTree
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newScheduler(t *testing.T, fake scheduler.Git) (*scheduler.Scheduler, *store.Store, store.Repo) {
	t.Helper()

	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	repo := store.Repo{
		ID:      "abc",
		URL:     "https://github.com/owner/repo",
		Owner:   "owner",
		Name:    "repo",
		Branch:  "main",
		Root:    dir,
		Path:    filepath.Join(dir, "repos", "owner", "repo"),
		Status:  "queued",
		AddedAt: time.Now().UTC(),
	}
	if err := st.Add(repo); err != nil {
		t.Fatal(err)
	}

	s := scheduler.New(st, fake, 15*time.Minute, time.Minute, 2, testLogger())
	return s, st, repo
}

func TestRunOnceSkipsUnchangedRepository(t *testing.T) {
	fake := newFakeGit()
	s, st, _ := newScheduler(t, fake)

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	s.RunOnce(context.Background(), now)

	got, _ := st.Repo("abc")
	if got.Status != "ok" {
		t.Fatalf("status = %q, want ok", got.Status)
	}
	if got.LastCommit != "same" {
		t.Fatalf("last commit = %q, want same", got.LastCommit)
	}
	if !got.LastCommitAt.Equal(fake.localCommitAt) {
		t.Fatalf("last commit time = %v, want %v", got.LastCommitAt, fake.localCommitAt)
	}
	if fake.count("Fetch") != 0 || fake.count("FastForward") != 0 {
		t.Fatalf("unchanged repo fetched: fetch=%d ff=%d", fake.count("Fetch"), fake.count("FastForward"))
	}
	if !got.NextCheckAt.Equal(now.Add(15 * time.Minute)) {
		t.Fatalf("next check = %v, want %v", got.NextCheckAt, now.Add(15*time.Minute))
	}
}

func TestRunOnceUpdatesChangedRepository(t *testing.T) {
	fake := newFakeGit()
	fake.remoteHead = "remote-new"
	s, st, _ := newScheduler(t, fake)

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	s.RunOnce(context.Background(), now)

	got, _ := st.Repo("abc")
	if got.Status != "updated" {
		t.Fatalf("status = %q, want updated", got.Status)
	}
	if got.LastCommit != "remote-new" {
		t.Fatalf("last commit = %q, want remote-new", got.LastCommit)
	}
	if !got.LastCommitAt.Equal(fake.remoteCommitAt) {
		t.Fatalf("last commit time = %v, want %v", got.LastCommitAt, fake.remoteCommitAt)
	}
	if fake.count("Fetch") != 1 || fake.count("FastForward") != 1 {
		t.Fatalf("changed repo did not fetch/ff: fetch=%d ff=%d", fake.count("Fetch"), fake.count("FastForward"))
	}
}

func TestRunOnceMarksLocalAheadAsDiverged(t *testing.T) {
	fake := newFakeGit()
	fake.remoteHead = "remote-new"
	fake.localHead = "local-only"
	fake.ffNoop = true
	s, st, _ := newScheduler(t, fake)

	s.RunOnce(context.Background(), time.Now())

	got, _ := st.Repo("abc")
	if got.Status != "diverged" {
		t.Fatalf("status = %q, want diverged", got.Status)
	}
	if got.LastCommit != "local-only" {
		t.Fatalf("last commit = %q, want local-only", got.LastCommit)
	}
}

func TestRunOnceKeepsDirtyRepository(t *testing.T) {
	fake := newFakeGit()
	fake.remoteHead = "remote-new"
	fake.clean = false
	s, st, _ := newScheduler(t, fake)

	s.RunOnce(context.Background(), time.Now())

	got, _ := st.Repo("abc")
	if got.Status != "dirty" {
		t.Fatalf("status = %q, want dirty", got.Status)
	}
	if fake.count("Fetch") != 1 {
		t.Fatalf("dirty repo fetch count = %d, want 1", fake.count("Fetch"))
	}
	if fake.count("FastForward") != 0 {
		t.Fatal("dirty repo was fast-forwarded")
	}
}

func TestRunOnceClonesMissingRepository(t *testing.T) {
	fake := newFakeGit()
	fake.workTree = false
	fake.remoteHead = "cloned-head"
	s, st, _ := newScheduler(t, fake)

	s.RunOnce(context.Background(), time.Now())

	got, _ := st.Repo("abc")
	if got.Status != "ok" {
		t.Fatalf("status = %q, want ok", got.Status)
	}
	if got.LastCommit != "cloned-head" {
		t.Fatalf("last commit = %q, want cloned-head", got.LastCommit)
	}
	if !got.LastCommitAt.Equal(fake.remoteCommitAt) {
		t.Fatalf("last commit time = %v, want %v", got.LastCommitAt, fake.remoteCommitAt)
	}
	if fake.count("Clone") != 1 {
		t.Fatalf("clone count = %d, want 1", fake.count("Clone"))
	}
}

func TestRunOnceMarksDivergedRepository(t *testing.T) {
	fake := newFakeGit()
	fake.remoteHead = "remote-new"
	fake.ffErr = errors.New("not a fast-forward")
	s, st, _ := newScheduler(t, fake)

	s.RunOnce(context.Background(), time.Now())

	got, _ := st.Repo("abc")
	if got.Status != "diverged" {
		t.Fatalf("status = %q, want diverged", got.Status)
	}
	if fake.count("FastForward") != 1 {
		t.Fatalf("fast-forward count = %d, want 1", fake.count("FastForward"))
	}
}

func TestFailureSchedulesBackoff(t *testing.T) {
	fake := newFakeGit()
	fake.remoteErr = errors.New("network down")
	s, st, _ := newScheduler(t, fake)

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	s.RunOnce(context.Background(), now)

	got, _ := st.Repo("abc")
	if got.Status != "unreachable" {
		t.Fatalf("status = %q, want unreachable", got.Status)
	}
	if got.Failures != 1 {
		t.Fatalf("failures = %d, want 1", got.Failures)
	}
	if !got.NextCheckAt.Equal(now.Add(15 * time.Minute)) {
		t.Fatalf("next check = %v, want %v", got.NextCheckAt, now.Add(15*time.Minute))
	}
}

func TestFailureKeepsLongInterval(t *testing.T) {
	fake := newFakeGit()
	fake.remoteErr = errors.New("network down")

	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	repo := store.Repo{
		ID:      "abc",
		URL:     "https://github.com/owner/repo",
		Owner:   "owner",
		Name:    "repo",
		Branch:  "main",
		Root:    dir,
		Path:    filepath.Join(dir, "repos", "owner", "repo"),
		Status:  "queued",
		AddedAt: time.Now().UTC(),
	}
	if err := st.Add(repo); err != nil {
		t.Fatal(err)
	}

	s := scheduler.New(st, fake, 2*time.Hour, time.Minute, 1, testLogger())
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	s.RunOnce(context.Background(), now)

	got, _ := st.Repo("abc")
	if !got.NextCheckAt.Equal(now.Add(2 * time.Hour)) {
		t.Fatalf("next check = %v, want %v", got.NextCheckAt, now.Add(2*time.Hour))
	}
}

func TestMissingBranchIsAnError(t *testing.T) {
	fake := newFakeGit()
	fake.remoteErr = fmt.Errorf("branch %q: %w", "main", gitops.ErrBranchMissing)
	s, st, _ := newScheduler(t, fake)

	s.RunOnce(context.Background(), time.Now())

	got, _ := st.Repo("abc")
	if got.Status != "error" {
		t.Fatalf("status = %q, want error", got.Status)
	}
}

func newReplaceRepo(t *testing.T, withCloneError, keep bool) (*fakeGit, *store.Store, store.Repo, string) {
	t.Helper()

	dir := t.TempDir()
	fake := newFakeGit()
	fake.workTree = false
	if withCloneError {
		fake.cloneErr = errors.New("clone failed")
	}

	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "repos", "owner", "repo")
	backup := path + ".bak"
	if err := os.MkdirAll(backup, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backup, "keep.txt"), []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}

	repo := store.Repo{
		ID:            "abc",
		URL:           "https://github.com/owner/repo",
		Owner:         "owner",
		Name:          "repo",
		Branch:        "main",
		Root:          dir,
		Path:          path,
		Status:        "queued",
		ReplaceBackup: backup,
		ReplaceKeep:   keep,
		AddedAt:       time.Now().UTC(),
	}
	if err := st.Add(repo); err != nil {
		t.Fatal(err)
	}
	return fake, st, repo, backup
}

func TestFailedReplaceRestoresOldFolder(t *testing.T) {
	fake, st, repo, _ := newReplaceRepo(t, true, true)
	s := scheduler.New(st, fake, time.Minute, time.Minute, 1, testLogger())

	s.RunOnce(context.Background(), time.Now())

	got, _ := st.Repo(repo.ID)
	if got.Status != "error" {
		t.Fatalf("status = %q, want error", got.Status)
	}
	if got.ReplaceBackup != "" {
		t.Fatalf("replace backup = %q, want cleared", got.ReplaceBackup)
	}
	if _, err := os.Stat(filepath.Join(repo.Path, "keep.txt")); err != nil {
		t.Fatalf("old folder was not restored: %v", err)
	}
}

func TestSuccessfulReplaceDiscardsOldFolder(t *testing.T) {
	fake, st, repo, backup := newReplaceRepo(t, false, false)
	s := scheduler.New(st, fake, time.Minute, time.Minute, 1, testLogger())

	s.RunOnce(context.Background(), time.Now())

	got, _ := st.Repo(repo.ID)
	if got.Status != "ok" {
		t.Fatalf("status = %q, want ok", got.Status)
	}
	if got.ReplaceBackup != "" {
		t.Fatalf("replace backup = %q, want cleared", got.ReplaceBackup)
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatalf("old folder still exists after a successful clone: %v", err)
	}
}

func TestSuccessfulReplaceKeepsBackupWhenRequested(t *testing.T) {
	fake, st, repo, backup := newReplaceRepo(t, false, true)
	s := scheduler.New(st, fake, time.Minute, time.Minute, 1, testLogger())

	s.RunOnce(context.Background(), time.Now())

	got, _ := st.Repo(repo.ID)
	if got.Status != "ok" {
		t.Fatalf("status = %q, want ok", got.Status)
	}
	if got.ReplaceBackup != "" {
		t.Fatalf("replace backup = %q, want cleared", got.ReplaceBackup)
	}
	if got.ReplaceKeep {
		t.Fatal("replace keep flag was not cleared")
	}
	if _, err := os.Stat(filepath.Join(backup, "keep.txt")); err != nil {
		t.Fatalf("backup was removed when it should be kept: %v", err)
	}
}

func TestWithRepoLockExcludesAnotherOperation(t *testing.T) {
	fake := newFakeGit()
	s, _, _ := newScheduler(t, fake)

	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.WithRepoLock("abc", func() error {
			close(entered)
			<-release
			return nil
		})
	}()

	<-entered
	if err := s.WithRepoLock("abc", func() error { return nil }); !errors.Is(err, scheduler.ErrAlreadySyncing) {
		t.Fatalf("second lock error = %v, want ErrAlreadySyncing", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first lock returned error: %v", err)
	}
}

func TestPausedRepositoryIsSkipped(t *testing.T) {
	fake := newFakeGit()
	s, st, _ := newScheduler(t, fake)

	if _, _, err := st.Update("abc", func(repo *store.Repo) { repo.Paused = true }); err != nil {
		t.Fatal(err)
	}
	s.RunOnce(context.Background(), time.Now())

	if fake.count("RemoteHead") != 0 || fake.count("Clone") != 0 {
		t.Fatal("paused repository was synced")
	}
}

func TestSyncRepoDoesNotRunTwice(t *testing.T) {
	fake := newFakeGit()
	fake.entered = make(chan struct{})
	fake.block = make(chan struct{})
	s, _, _ := newScheduler(t, fake)

	done := make(chan error, 1)
	go func() {
		done <- s.SyncRepo(context.Background(), "abc")
	}()

	select {
	case <-fake.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first sync did not start")
	}

	if err := s.SyncRepo(context.Background(), "abc"); !errors.Is(err, scheduler.ErrAlreadySyncing) {
		t.Fatalf("second sync error = %v, want ErrAlreadySyncing", err)
	}

	close(fake.block)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("first sync returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first sync did not finish")
	}
}

func TestRecoverResetsInProgressStatus(t *testing.T) {
	fake := newFakeGit()
	s, st, _ := newScheduler(t, fake)

	if _, _, err := st.Update("abc", func(repo *store.Repo) {
		repo.Status = "checking"
		repo.NextCheckAt = time.Now().Add(time.Hour)
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.Recover(); err != nil {
		t.Fatalf("Recover returned error: %v", err)
	}

	got, _ := st.Repo("abc")
	if got.Status != "queued" {
		t.Fatalf("status = %q, want queued", got.Status)
	}
	if got.NextCheckAt.After(time.Now()) {
		t.Fatalf("next check was not reset: %v", got.NextCheckAt)
	}
	if !got.LastCommitAt.Equal(fake.localCommitAt) {
		t.Fatalf("LastCommitAt = %v, want backfilled %v", got.LastCommitAt, fake.localCommitAt)
	}
}

func TestRunOnceSkipsFutureRepository(t *testing.T) {
	fake := newFakeGit()
	s, st, _ := newScheduler(t, fake)

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	if _, _, err := st.Update("abc", func(repo *store.Repo) {
		repo.NextCheckAt = now.Add(time.Hour)
	}); err != nil {
		t.Fatal(err)
	}

	s.RunOnce(context.Background(), now)
	if fake.count("RemoteHead") != 0 {
		t.Fatal("future repository was checked early")
	}
}
