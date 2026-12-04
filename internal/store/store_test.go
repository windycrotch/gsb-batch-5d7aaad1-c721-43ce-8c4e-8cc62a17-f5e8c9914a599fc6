package store_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/desynkro/repoherder/internal/store"
)

func TestOpenCreatesState(t *testing.T) {
	dir := t.TempDir()

	s, err := store.Open(dir)
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	if s.Snapshot().Version != 1 {
		t.Fatalf("version = %d, want 1", s.Snapshot().Version)
	}
	if len(s.Repos()) != 0 {
		t.Fatalf("Repos = %v, want empty", s.Repos())
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); err != nil {
		t.Fatalf("state.json was not created: %v", err)
	}
}

func TestAddPersistsAcrossOpen(t *testing.T) {
	dir := t.TempDir()
	repo := store.Repo{
		ID:           "abc",
		URL:          "https://gitlab.com/group/subgroup/repo",
		Host:         "gitlab.com",
		Owner:        "group/subgroup",
		Name:         "repo",
		IncludeHost:  true,
		Branch:       "main",
		Category:     "Tools",
		Subdir:       "My Game",
		Flat:         true,
		Root:         filepath.Join(dir, "repos"),
		Path:         filepath.Join(dir, "repos", "My Game", "Tools", "gitlab.com", "repo"),
		Status:       "queued",
		AddedAt:      time.Now().UTC(),
		LastCommitAt: time.Date(2026, 12, 2, 12, 34, 56, 0, time.UTC),
	}

	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Add(repo); err != nil {
		t.Fatalf("Add returned error: %v", err)
	}

	s2, err := store.Open(dir)
	if err != nil {
		t.Fatalf("reopen returned error: %v", err)
	}
	got, ok := s2.Repo("abc")
	if !ok {
		t.Fatal("repo abc was not persisted")
	}
	if got.URL != repo.URL || got.Path != repo.Path || got.Status != "queued" || got.Category != "Tools" || got.Subdir != "My Game" || !got.Flat {
		t.Fatalf("persisted repo = %+v, want %+v", got, repo)
	}
	if got.Host != "gitlab.com" || got.Owner != "group/subgroup" || !got.IncludeHost {
		t.Fatalf("persisted host fields = %+v", got)
	}
	if !got.LastCommitAt.Equal(repo.LastCommitAt) {
		t.Fatalf("LastCommitAt = %v, want %v", got.LastCommitAt, repo.LastCommitAt)
	}
}

func TestCustomHostsPersist(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddCustomHost("Git.Example.com"); err != nil {
		t.Fatalf("AddCustomHost returned error: %v", err)
	}
	if err := s.AddCustomHost("git.example.com"); err != nil {
		t.Fatalf("AddCustomHost duplicate returned error: %v", err)
	}
	if hosts := s.CustomHosts(); len(hosts) != 1 || hosts[0] != "git.example.com" {
		t.Fatalf("CustomHosts = %v", hosts)
	}

	s2, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if hosts := s2.CustomHosts(); len(hosts) != 1 || hosts[0] != "git.example.com" {
		t.Fatalf("persisted CustomHosts = %v", hosts)
	}

	removed, err := s2.RemoveCustomHost("git.example.com")
	if err != nil || !removed {
		t.Fatalf("RemoveCustomHost = %v, %v", removed, err)
	}
	s3, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if hosts := s3.CustomHosts(); len(hosts) != 0 {
		t.Fatalf("CustomHosts after removal = %v", hosts)
	}
}

func TestAddRejectsDuplicates(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	first := store.Repo{ID: "one", URL: "https://github.com/o/r", Path: "/tmp/r"}
	if err := s.Add(first); err != nil {
		t.Fatal(err)
	}

	duplicates := []store.Repo{
		{ID: "one", URL: "https://github.com/o/other", Path: "/tmp/other"},
		{ID: "two", URL: "https://github.com/o/r", Path: "/tmp/other"},
		{ID: "three", URL: "https://github.com/o/other", Path: "/tmp/r"},
	}
	for _, repo := range duplicates {
		if err := s.Add(repo); err == nil {
			t.Fatalf("Add(%+v) succeeded, want duplicate error", repo)
		}
	}
}

func TestAddAllowsAnotherBranch(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	first := store.Repo{ID: "one", URL: "https://github.com/o/r", Branch: "main", Path: "/tmp/r"}
	if err := s.Add(first); err != nil {
		t.Fatal(err)
	}
	second := store.Repo{ID: "two", URL: "https://github.com/o/r", Branch: "dev", Path: "/tmp/r-dev"}
	if err := s.Add(second); err != nil {
		t.Fatalf("Add another branch returned error: %v", err)
	}

	if got := (store.Repo{Name: "repo"}).FolderName(); got != "repo" {
		t.Fatalf("FolderName without Folder = %q, want repo", got)
	}
	if got := (store.Repo{Name: "repo", Folder: "repo-dev"}).FolderName(); got != "repo-dev" {
		t.Fatalf("FolderName = %q, want repo-dev", got)
	}
}

func TestAddRejectsSameURLAndBranch(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := s.Add(store.Repo{ID: "one", URL: "https://github.com/o/r", Branch: "main", Path: "/tmp/r"}); err != nil {
		t.Fatal(err)
	}
	duplicate := store.Repo{ID: "two", URL: "https://github.com/O/R", Branch: "main", Path: "/tmp/r-other"}
	if err := s.Add(duplicate); err == nil {
		t.Fatal("Add accepted the same URL and branch at another path")
	}
}

func TestUpdateAndRemove(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Add(store.Repo{ID: "abc", URL: "https://github.com/o/r", Path: "/tmp/r"}); err != nil {
		t.Fatal(err)
	}

	updated, ok, err := s.Update("abc", func(repo *store.Repo) {
		repo.Status = "ok"
		repo.Failures = 2
	})
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if !ok || updated.Status != "ok" || updated.Failures != 2 {
		t.Fatalf("Update = %+v, %t; want status ok and 2 failures", updated, ok)
	}

	if _, ok, err := s.Update("missing", func(*store.Repo) {}); err != nil || ok {
		t.Fatalf("Update(missing) = ok=%t err=%v, want false and nil", ok, err)
	}

	removed, err := s.Remove("abc")
	if err != nil || !removed {
		t.Fatalf("Remove = %t, %v; want true, nil", removed, err)
	}
	if _, ok := s.Repo("abc"); ok {
		t.Fatal("repo abc still present after Remove")
	}
}

func TestAdminHash(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.AdminHash() != "" {
		t.Fatal("fresh store has an admin hash")
	}
	if err := s.SetAdminHash("argon2id$test"); err != nil {
		t.Fatalf("SetAdminHash returned error: %v", err)
	}

	s2, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s2.AdminHash() != "argon2id$test" {
		t.Fatalf("AdminHash = %q", s2.AdminHash())
	}
}

func TestCorruptStateFailsOpen(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Open(dir); err == nil {
		t.Fatal("Open accepted corrupt state")
	}
}

func TestRecoversFromBackup(t *testing.T) {
	dir := t.TempDir()
	state := store.State{
		Version: 1,
		Repos:   []store.Repo{{ID: "abc", URL: "https://github.com/o/r", Path: "/tmp/r"}},
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json.bak"), raw, 0600); err != nil {
		t.Fatal(err)
	}

	s, err := store.Open(dir)
	if err != nil {
		t.Fatalf("Open did not recover the backup: %v", err)
	}
	if _, ok := s.Repo("abc"); !ok {
		t.Fatal("backup repo was not recovered")
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); err != nil {
		t.Fatalf("recovered state.json was not written: %v", err)
	}
}

func TestStateFileIsPrivate(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Add(store.Repo{ID: "abc", URL: "https://github.com/o/r", Path: "/tmp/r"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Fatalf("state.json mode = %o, want 600", got)
	}
}

func TestConcurrentUpdates(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Add(store.Repo{ID: "abc", URL: "https://github.com/o/r", Path: "/tmp/r"}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 25; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, err := s.Update("abc", func(repo *store.Repo) {
				repo.Message = fmt.Sprintf("update-%d", i)
				repo.Failures++
			})
			if err != nil {
				t.Errorf("Update returned error: %v", err)
			}
		}(i)
	}
	wg.Wait()

	got, ok := s.Repo("abc")
	if !ok {
		t.Fatal("repo disappeared")
	}
	if got.Failures != 25 {
		t.Fatalf("Failures = %d, want 25", got.Failures)
	}
}
