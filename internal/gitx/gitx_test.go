package gitx

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func need(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
}

// g runs git in dir with a fixed identity and returns trimmed output.
func g(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "init.defaultBranch=trunk"}, args...)
	out, err := cmd{dir: dir}.line(full...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newRepo makes a repository with two commits and an uncommitted change.
func newRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	g(t, dir, "init", "--quiet")
	write(t, dir, "README.md", "one\n")
	write(t, dir, "src/a.go", "package a\n")
	write(t, dir, "docs/d.md", "docs\n")
	g(t, dir, "add", ".")
	g(t, dir, "commit", "--quiet", "-m", "first")
	write(t, dir, "src/b.go", "package b\n")
	g(t, dir, "add", ".")
	g(t, dir, "commit", "--quiet", "-m", "second")
	write(t, dir, "README.md", "one, edited and not committed\n")
	write(t, dir, "staged.txt", "staged\n")
	g(t, dir, "add", "staged.txt")
	return dir
}

// state is everything a snapshot must leave alone.
func state(t *testing.T, dir string) string {
	t.Helper()
	return strings.Join([]string{
		g(t, dir, "for-each-ref"), g(t, dir, "status", "--porcelain=v2", "--branch"),
		g(t, dir, "diff", "--cached", "--stat"), g(t, dir, "stash", "list"), g(t, dir, "rev-parse", "HEAD"),
	}, "\n--\n")
}

func commitFile(t *testing.T, dir, name, content string) {
	t.Helper()
	write(t, dir, name, content)
	g(t, dir, "add", name)
	g(t, dir, "commit", "--quiet", "-m", "work on "+name)
}

func TestSnapshotIsDeterministicAndLeavesTheRepositoryAlone(t *testing.T) {
	need(t)
	repo := newRepo(t)
	before := state(t, repo)
	out := t.TempDir()
	c1, err := Snapshot(repo, "HEAD", nil, filepath.Join(out, "1.bundle"))
	if err != nil {
		t.Fatal(err)
	}
	c2, err := Snapshot(repo, "trunk", nil, filepath.Join(out, "2.bundle"))
	if err != nil || c1 != c2 {
		t.Fatalf("same input, different commits: %s %s %v", c1, c2, err)
	}
	if after := state(t, repo); after != before {
		t.Fatalf("the repository changed:\n%s\n--- became ---\n%s", before, after)
	}
	if _, err := (cmd{dir: repo}).git("cat-file", "-e", c1+"^{commit}"); err == nil {
		t.Fatal("the snapshot commit was written into the source repository")
	}
	prev, err := Snapshot(repo, "HEAD~1", nil, filepath.Join(out, "3.bundle"))
	if err != nil || prev == c1 {
		t.Fatalf("a different tree gave the same commit: %s %v", prev, err)
	}
	clone := filepath.Join(t.TempDir(), "w")
	if err := Unpack(filepath.Join(out, "1.bundle"), clone); err != nil {
		t.Fatal(err)
	}
	if parents := g(t, clone, "rev-list", "--parents", "-n1", "HEAD"); parents != c1 {
		t.Fatalf("the snapshot must be one parentless commit %s, got %q", c1, parents)
	}
	if got, _ := os.ReadFile(filepath.Join(clone, "src", "b.go")); string(got) != "package b\n" {
		t.Fatalf("not checked out: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(clone, "README.md")); string(got) != "one\n" {
		t.Fatalf("the snapshot holds the commit's tree, not the work tree: %q", got)
	}
}

func TestSnapshotRoundTripGivesTheOwnerTheWorkersCommits(t *testing.T) {
	need(t)
	repo := newRepo(t)
	before := g(t, repo, "rev-parse", "HEAD")
	dir := t.TempDir()
	input := filepath.Join(dir, "in.bundle")
	base, err := Snapshot(repo, "HEAD", nil, input)
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "work")
	if err := Unpack(input, work); err != nil {
		t.Fatal(err)
	}
	commitFile(t, work, "src/new.go", "package n\n")
	result := filepath.Join(dir, "out.bundle")
	if err := Result(work, base, result); err != nil {
		t.Fatal(err)
	}
	got, err := Fetch(repo, input, result, "task-1")
	ref := got.Ref
	if err != nil || ref != "refs/heads/imece/task-1" || !got.Replayed || got.Original != "refs/imece/result/task-1" {
		t.Fatalf("fetch: %+v %v", got, err)
	}
	if got := g(t, repo, "show", ref+":src/new.go"); got != "package n" {
		t.Fatalf("the worker's file: %q", got)
	}
	if got := g(t, repo, "show", ref+":src/b.go"); got != "package b" {
		t.Fatalf("the snapshot's file: %q", got)
	}
	if g(t, repo, "rev-parse", "HEAD") != before || g(t, repo, "rev-parse", "--abbrev-ref", "HEAD") != "trunk" {
		t.Fatal("the checked-out branch moved")
	}
	if got := g(t, repo, "rev-parse", "refs/imece/base/task-1"); got != base {
		t.Fatalf("base ref %s, want %s", got, base)
	}
	// The branch continues the owner's history, so it merges like any other.
	if got := g(t, repo, "merge-base", "HEAD", ref); got != before {
		t.Fatalf("merge base of the branch is %q, want the commit the snapshot was taken from (%s)", got, before)
	}
	if got := g(t, repo, "rev-list", "--count", "HEAD.."+ref); got != "1" {
		t.Fatalf("%s commits on the branch, want the worker's one", got)
	}
	if got := g(t, repo, "log", "-1", "--format=%s", ref); got == "" || strings.HasPrefix(got, "imece snapshot") {
		t.Fatalf("the branch tip is %q, want the worker's commit", got)
	}
	if _, err := Fetch(repo, input, result, "task-1"); err != nil {
		t.Fatalf("fetching twice: %v", err)
	}
	if _, err := Fetch(repo, input, result, "a..b"); err == nil {
		t.Fatal("a task ID that is no ref name was accepted")
	}
}

func TestSnapshotOfSomePathsKeepsOnlyThose(t *testing.T) {
	need(t)
	repo := newRepo(t)
	dir := t.TempDir()
	b := filepath.Join(dir, "p.bundle")
	c, err := Snapshot(repo, "HEAD", []string{"src", "README.md"}, b)
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "w")
	if err := Unpack(b, work); err != nil {
		t.Fatal(err)
	}
	if got := g(t, work, "ls-tree", "-r", "--name-only", "HEAD"); got != "README.md\nsrc/a.go\nsrc/b.go" {
		t.Fatalf("files: %q", got)
	}
	if _, err := os.Stat(filepath.Join(work, "docs")); err == nil {
		t.Fatal("docs was checked out")
	}
	again, err := Snapshot(repo, "HEAD", []string{"src", "README.md"}, filepath.Join(dir, "q.bundle"))
	if err != nil || again != c {
		t.Fatalf("not deterministic: %s %s %v", c, again, err)
	}
	if _, err := Snapshot(repo, "HEAD", []string{"nothing-here"}, filepath.Join(dir, "r.bundle")); err == nil {
		t.Fatal("paths that match nothing were accepted")
	}
	if _, err := Snapshot(repo, "HEAD", []string{"../x"}, filepath.Join(dir, "s.bundle")); err == nil {
		t.Fatal("a path outside the repository was accepted")
	}
}

func TestFullRoundTripKeepsHistory(t *testing.T) {
	need(t)
	repo := newRepo(t)
	dir := t.TempDir()
	input := filepath.Join(dir, "full.bundle")
	if err := Full(repo, "HEAD", input); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "w")
	if err := Unpack(input, work); err != nil {
		t.Fatal(err)
	}
	if n := g(t, work, "rev-list", "--count", "HEAD"); n != "2" {
		t.Fatalf("history length %s, want 2", n)
	}
	base := g(t, work, "rev-parse", "HEAD")
	commitFile(t, work, "src/c.go", "package c\n")
	result := filepath.Join(dir, "res.bundle")
	if err := Result(work, base, result); err != nil {
		t.Fatal(err)
	}
	fetched, err := Fetch(repo, input, result, "full-1")
	ref := fetched.Ref
	if err != nil {
		t.Fatal(err)
	}
	if got := g(t, repo, "show", ref+":src/c.go"); got != "package c" {
		t.Fatalf("file %q", got)
	}
	if got := g(t, repo, "rev-parse", ref+"~1"); got != base {
		t.Fatalf("the result is not on top of %s: %s", base, got)
	}
	if err := Result(work, "HEAD", filepath.Join(dir, "empty.bundle")); err == nil {
		t.Fatal("an empty result was bundled")
	}
}

func TestBadRefsAreRefused(t *testing.T) {
	need(t)
	repo := newRepo(t)
	out := filepath.Join(t.TempDir(), "x.bundle")
	for _, ref := range []string{"", "--all", "no-such-branch"} {
		if _, err := Snapshot(repo, ref, nil, out); err == nil {
			t.Errorf("snapshot of %q accepted", ref)
		}
	}
}

// A snapshot of some paths gives the worker only those; its commits, replayed
// on the owner's commit, change those files and keep every other one.
func TestAPathSnapshotsResultKeepsTheRestOfTheRepository(t *testing.T) {
	need(t)
	repo := newRepo(t)
	head := g(t, repo, "rev-parse", "HEAD")
	dir := t.TempDir()
	input := filepath.Join(dir, "in.bundle")
	base, err := Snapshot(repo, "HEAD", []string{"src"}, input)
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "work")
	if err := Unpack(input, work); err != nil {
		t.Fatal(err)
	}
	commitFile(t, work, "src/a.go", "package a // fixed\n")
	commitFile(t, work, "src/c.go", "package c\n")
	result := filepath.Join(dir, "out.bundle")
	if err := Result(work, base, result); err != nil {
		t.Fatal(err)
	}
	fetched, err := Fetch(repo, input, result, "paths-1")
	if err != nil {
		t.Fatal(err)
	}
	ref := fetched.Ref
	if got := g(t, repo, "merge-base", "HEAD", ref); got != head {
		t.Fatalf("merge base %q, want %s", got, head)
	}
	if got := g(t, repo, "diff", "--name-status", "HEAD", ref); got != "M\tsrc/a.go\nA\tsrc/c.go" {
		t.Fatalf("the branch changes:\n%s", got)
	}
	if got := g(t, repo, "rev-list", "--count", "HEAD.."+ref); got != "2" {
		t.Fatalf("%s commits on the branch, want the worker's two", got)
	}
}

// A branch the owner has checked out, say to review it in a work tree, is
// never moved by a later fetch.
func TestFetchLeavesACheckedOutBranchAlone(t *testing.T) {
	need(t)
	repo := newRepo(t)
	dir := t.TempDir()
	input := filepath.Join(dir, "in.bundle")
	base, err := Snapshot(repo, "HEAD", nil, input)
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "work")
	if err := Unpack(input, work); err != nil {
		t.Fatal(err)
	}
	commitFile(t, work, "src/new.go", "package n\n")
	result := filepath.Join(dir, "out.bundle")
	if err := Result(work, base, result); err != nil {
		t.Fatal(err)
	}
	if _, err := Fetch(repo, input, result, "wt-1"); err != nil {
		t.Fatal(err)
	}
	review := filepath.Join(dir, "review")
	g(t, repo, "worktree", "add", "--quiet", review, "imece/wt-1")
	before := g(t, review, "rev-parse", "HEAD")

	commitFile(t, work, "src/more.go", "package n\n") // the worker sends a new result
	if err := Result(work, base, result); err != nil {
		t.Fatal(err)
	}
	if _, err := Fetch(repo, input, result, "wt-1"); err == nil {
		t.Fatal("a fetch moved a branch that a work tree has checked out")
	}
	if got := g(t, review, "rev-parse", "HEAD"); got != before {
		t.Fatalf("the work tree's HEAD moved from %s to %s", before, got)
	}
	if got := g(t, review, "status", "--porcelain"); got != "" {
		t.Fatalf("the work tree changed:\n%s", got)
	}
}

func TestCommitRecordsTheWorkTreeWithoutHooks(t *testing.T) {
	need(t)
	dir := newRepo(t)
	// A hook in the repository must not run: the repository came from another member.
	write(t, dir, ".git/hooks/pre-commit", "#!/bin/sh\ntouch ran-a-hook\n")
	if err := os.Chmod(filepath.Join(dir, ".git", "hooks", "pre-commit"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "docs", "d.md")); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "new/c.go", "package c\n")
	got, err := Commit(dir, "--amend looks like an option\n\nand has a body")
	if err != nil {
		t.Fatal(err)
	}
	want := "README.md docs/d.md new/c.go staged.txt"
	if strings.Join(got.Files, " ") != want || got.Commit != g(t, dir, "rev-parse", "HEAD") {
		t.Fatalf("commit: %+v", got)
	}
	if msg := g(t, dir, "log", "-1", "--format=%an|%B"); msg != "imece worker|--amend looks like an option\n\nand has a body" {
		t.Fatalf("message: %q", msg)
	}
	if n := g(t, dir, "rev-list", "--count", "HEAD"); n != "3" {
		t.Fatalf("commits: %s", n)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran-a-hook")); err == nil {
		t.Fatal("a hook ran")
	}
	if _, err := Commit(dir, "again"); err != ErrNothingToCommit {
		t.Fatalf("a clean tree: %v", err)
	}
	if _, err := Commit(dir, "  "); err == nil {
		t.Fatal("an empty message was accepted")
	}
}

func TestCommitTrackedLeavesNewFilesOut(t *testing.T) {
	need(t)
	dir := newRepo(t)
	write(t, dir, "README.md", "changed\n")
	write(t, dir, "Assets/Tool.meta", "made by a tool\n")
	before := g(t, dir, "status", "--porcelain")
	got, err := CommitTracked(dir, "tracked only")
	if err != nil {
		t.Fatalf("%v (status before: %q)", err, before)
	}
	if strings.Join(got.Left, " ") != "Assets/Tool.meta" || slices.Contains(got.Files, "Assets/Tool.meta") || !slices.Contains(got.Files, "README.md") {
		t.Fatalf("commit: %+v", got)
	}
	if st := g(t, dir, "status", "--porcelain", "--untracked-files=all"); st != "?? Assets/Tool.meta" {
		t.Fatalf("status after: %q", st)
	}
	again, err := CommitTracked(dir, "again")
	if err != ErrNothingToCommit || strings.Join(again.Left, " ") != "Assets/Tool.meta" {
		t.Fatalf("nothing tracked to commit: %+v %v", again, err)
	}
}
