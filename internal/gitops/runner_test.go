package gitops_test

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/desynkro/repoherder/internal/gitops"
)

func newRunner() *gitops.Runner {
	return gitops.New("git", 20*time.Second, nil, "https:file")
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestDefaultBranch(t *testing.T) {
	repo := newTestRepo(t)
	runner := newRunner()

	branch, err := runner.DefaultBranch(testContext(t), repo.Bare)
	if err != nil {
		t.Fatalf("DefaultBranch returned error: %v", err)
	}
	if branch != "main" {
		t.Fatalf("DefaultBranch = %q, want main", branch)
	}
}

func TestListBranches(t *testing.T) {
	repo := newTestRepo(t)
	runGit(t, repo.Seed, "branch", "dev")
	runGit(t, repo.Seed, "push", "origin", "dev")

	list, err := newRunner().ListBranches(testContext(t), repo.Bare)
	if err != nil {
		t.Fatalf("ListBranches returned error: %v", err)
	}
	if list.Default != "main" {
		t.Fatalf("default = %q, want main", list.Default)
	}
	want := []string{"dev", "main"}
	if len(list.Names) != len(want) {
		t.Fatalf("branches = %v, want %v", list.Names, want)
	}
	for index, name := range want {
		if list.Names[index] != name {
			t.Fatalf("branches = %v, want %v", list.Names, want)
		}
	}
}

func TestCloneKeepsHistory(t *testing.T) {
	repo := newTestRepo(t)
	runner := newRunner()
	dest := filepath.Join(t.TempDir(), "clone")

	head, err := runner.Clone(testContext(t), repo.Bare, "main", dest)
	if err != nil {
		t.Fatalf("Clone returned error: %v", err)
	}
	if len(head) != 40 {
		t.Fatalf("Clone head = %q, want a full SHA", head)
	}
	if _, err := os.Stat(filepath.Join(dest, "file.txt")); err != nil {
		t.Fatalf("cloned file not found: %v", err)
	}
	branch, err := runner.CurrentBranch(testContext(t), dest)
	if err != nil {
		t.Fatalf("CurrentBranch returned error: %v", err)
	}
	if branch != "main" {
		t.Fatalf("CurrentBranch = %q, want main", branch)
	}
	count := strings.TrimSpace(runGit(t, dest, "rev-list", "--count", "HEAD"))
	if count != "1" {
		t.Fatalf("history count = %q, want 1", count)
	}
}

func TestCloneRejectsExistingDestination(t *testing.T) {
	repo := newTestRepo(t)
	runner := newRunner()
	dest := filepath.Join(t.TempDir(), "clone")
	writeTestFile(t, dest, "already here")

	if _, err := runner.Clone(testContext(t), repo.Bare, "main", dest); err == nil {
		t.Fatal("Clone overwrote an existing destination")
	}
}

func TestIsCleanDetectsModifiedFile(t *testing.T) {
	repo := newTestRepo(t)
	runner := newRunner()
	dest := filepath.Join(t.TempDir(), "clone")

	if _, err := runner.Clone(testContext(t), repo.Bare, "main", dest); err != nil {
		t.Fatal(err)
	}
	clean, err := runner.IsClean(testContext(t), dest)
	if err != nil {
		t.Fatalf("IsClean returned error: %v", err)
	}
	if !clean {
		t.Fatal("fresh clone is not clean")
	}

	writeTestFile(t, filepath.Join(dest, "file.txt"), "local change")
	clean, err = runner.IsClean(testContext(t), dest)
	if err != nil {
		t.Fatalf("IsClean returned error: %v", err)
	}
	if clean {
		t.Fatal("modified clone is still reported clean")
	}
}

func TestFastForwardMovesToNewRemoteCommit(t *testing.T) {
	repo := newTestRepo(t)
	runner := newRunner()
	dest := filepath.Join(t.TempDir(), "clone")

	before, err := runner.Clone(testContext(t), repo.Bare, "main", dest)
	if err != nil {
		t.Fatal(err)
	}

	repo.commit(t, "two", "Second commit")
	if err := runner.Fetch(testContext(t), dest); err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}
	if err := runner.FastForward(testContext(t), dest, "main"); err != nil {
		t.Fatalf("FastForward returned error: %v", err)
	}

	after, err := runner.Head(testContext(t), dest)
	if err != nil {
		t.Fatal(err)
	}
	if after == before {
		t.Fatal("HEAD did not move after fast-forward")
	}
	content, err := os.ReadFile(filepath.Join(dest, "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "two" {
		t.Fatalf("file content = %q, want two", content)
	}
}

func TestFastForwardRefusesDivergedHistory(t *testing.T) {
	repo := newTestRepo(t)
	runner := newRunner()
	dest := filepath.Join(t.TempDir(), "clone")

	if _, err := runner.Clone(testContext(t), repo.Bare, "main", dest); err != nil {
		t.Fatal(err)
	}

	// A local commit makes the histories diverge once the remote also moves.
	runGit(t, dest, "config", "user.name", "Local User")
	runGit(t, dest, "config", "user.email", "local@example.invalid")
	writeTestFile(t, filepath.Join(dest, "local.txt"), "local")
	runGit(t, dest, "add", ".")
	runGit(t, dest, "commit", "-m", "Local commit")
	localHead, err := runner.Head(testContext(t), dest)
	if err != nil {
		t.Fatal(err)
	}

	repo.commit(t, "remote", "Remote commit")
	if err := runner.Fetch(testContext(t), dest); err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}
	if err := runner.FastForward(testContext(t), dest, "main"); err == nil {
		t.Fatal("FastForward accepted diverged history")
	}

	after, err := runner.Head(testContext(t), dest)
	if err != nil {
		t.Fatal(err)
	}
	if after != localHead {
		t.Fatalf("HEAD moved from %s to %s after a refused fast-forward", localHead, after)
	}
}

func TestHeadInfoReturnsCommitTimestamp(t *testing.T) {
	repo := newTestRepo(t)
	runner := newRunner()
	dest := filepath.Join(t.TempDir(), "clone")

	head, err := runner.Clone(testContext(t), repo.Bare, "main", dest)
	if err != nil {
		t.Fatal(err)
	}

	gotHead, gotTime, err := runner.HeadInfo(testContext(t), dest)
	if err != nil {
		t.Fatalf("HeadInfo returned error: %v", err)
	}
	if gotHead != head {
		t.Fatalf("HeadInfo head = %q, want %q", gotHead, head)
	}
	if gotTime.IsZero() {
		t.Fatal("HeadInfo returned a zero commit timestamp")
	}

	raw := strings.TrimSpace(runGit(t, dest, "show", "-s", "--format=%aI", "HEAD"))
	want, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t.Fatalf("parse expected commit time: %v", err)
	}
	if !gotTime.Equal(want) {
		t.Fatalf("HeadInfo time = %v, want %v", gotTime, want)
	}
}

func TestArchiveZipStreamsTrackedFiles(t *testing.T) {
	repo := newTestRepo(t)
	runner := newRunner()
	dest := filepath.Join(t.TempDir(), "clone")

	if _, err := runner.Clone(testContext(t), repo.Bare, "main", dest); err != nil {
		t.Fatal(err)
	}

	var archive bytes.Buffer
	if err := runner.ArchiveZip(testContext(t), dest, &archive); err != nil {
		t.Fatalf("ArchiveZip returned error: %v", err)
	}

	reader, err := zip.NewReader(bytes.NewReader(archive.Bytes()), int64(archive.Len()))
	if err != nil {
		t.Fatalf("archive is not a zip: %v", err)
	}
	if len(reader.File) == 0 {
		t.Fatal("archive is empty")
	}
	found := false
	for _, file := range reader.File {
		if file.Name == "file.txt" {
			found = true
			content, err := file.Open()
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(content)
			content.Close()
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != "one" {
				t.Fatalf("file content = %q, want one", data)
			}
		}
	}
	if !found {
		t.Fatal("file.txt is missing from the archive")
	}
}

func TestRemoteHeadRejectsMissingBranch(t *testing.T) {
	repo := newTestRepo(t)
	runner := newRunner()

	if _, err := runner.RemoteHead(testContext(t), repo.Bare, "does-not-exist"); err == nil {
		t.Fatal("RemoteHead accepted a missing branch")
	}
}

func TestCloneCleansPartialDirectoryOnFailure(t *testing.T) {
	repo := newTestRepo(t)
	runner := newRunner()
	parent := t.TempDir()
	dest := filepath.Join(parent, "clone")

	if _, err := runner.Clone(testContext(t), repo.Bare, "missing-branch", dest); err == nil {
		t.Fatal("Clone succeeded with a missing branch")
	}

	matches, err := filepath.Glob(filepath.Join(parent, "clone.partial-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("partial directories left behind: %v", matches)
	}
}
