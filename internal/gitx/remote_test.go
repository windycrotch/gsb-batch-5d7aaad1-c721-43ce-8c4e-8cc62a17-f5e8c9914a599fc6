package gitx

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// localRemotes lets tests use file:// remotes; production allows only https and ssh.
func localRemotes(t *testing.T) {
	t.Helper()
	old := RemoteProtocols
	RemoteProtocols = append([]string{"file"}, old...)
	t.Cleanup(func() { RemoteProtocols = old })
}

func TestCheckRemote(t *testing.T) {
	for _, ok := range []string{"https://github.com/a/b.git", "ssh://git@github.com/a/b.git", "git@github.com:a/b.git",
		"github.com:a/b", "https://user@host.example/x"} {
		if err := CheckRemote(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-u=x", "file:///etc", "/home/me/repo", "../repo", "ext::sh -c id", "http://h/x",
		"https://u:secret@h/x", "git://h/x", "C:/repo", "https://h/x y", "fd::5"} {
		if err := CheckRemote(bad); err == nil {
			t.Errorf("%q was allowed", bad)
		}
	}
}

func TestCloneRemoteAndBringTheResultBack(t *testing.T) {
	need(t)
	localRemotes(t)
	ctx := context.Background()
	src := newRepo(t)
	g(t, src, "tag", "-a", "-m", "v1", "v1", "HEAD~1")
	url := "file://" + filepath.ToSlash(src)
	head := g(t, src, "rev-parse", "HEAD")
	if got, branch, err := ResolveRemote(ctx, url, ""); err != nil || got != head || branch != "trunk" {
		t.Fatalf("resolve HEAD: %s %q %v", got, branch, err)
	}
	first := g(t, src, "rev-parse", "HEAD~1")
	if got, branch, err := ResolveRemote(ctx, url, "v1"); err != nil || got != first || branch != "" {
		t.Fatalf("resolve an annotated tag: %s %q %v, want %s", got, branch, err, first)
	}
	if _, _, err := ResolveRemote(ctx, url, "nope"); err == nil {
		t.Fatal("a missing ref resolved")
	}

	// The worker: a shallow clone of the base, a commit, a bundle of base..HEAD.
	work := filepath.Join(t.TempDir(), "repo")
	if err := CloneRemote(ctx, url, first, true, work, ""); err != nil {
		t.Fatal(err)
	}
	if n := g(t, work, "rev-list", "--count", "HEAD"); n != "1" {
		t.Fatalf("a shallow clone has %s commits", n)
	}
	if err := CloneRemote(ctx, url, head, true, work, ""); err == nil {
		t.Fatal("a clone over an existing directory")
	}
	if got := g(t, work, "rev-parse", BaseRef); got != first {
		t.Fatalf("the clone's %s: %s, want %s", BaseRef, got, first)
	}
	// From the head of a branch, or of the default branch: the commit it
	// started from is in BaseRef.
	for _, from := range []string{BranchHead(""), BranchHead("trunk")} {
		tipWork := filepath.Join(t.TempDir(), "repo")
		if err := CloneRemote(ctx, url, from, true, tipWork, ""); err != nil {
			t.Fatalf("clone from %s: %v", from, err)
		}
		if got := g(t, tipWork, "rev-parse", BaseRef); got != head || g(t, tipWork, "rev-parse", "HEAD") != head {
			t.Fatalf("clone from %s: %s %s, want %s", from, BaseRef, got, head)
		}
	}
	for _, bad := range []string{"refs/heads/a..b", "refs/tags/v1", "main", "-x"} {
		if err := CloneRemote(ctx, url, bad, true, filepath.Join(t.TempDir(), "repo"), ""); err == nil || !strings.Contains(err.Error(), "bad commit") {
			t.Fatalf("clone from %q: %v", bad, err)
		}
	}
	if err := CloneRemote(ctx, url, BranchHead("nope"), true, filepath.Join(t.TempDir(), "repo"), ""); err == nil {
		t.Fatal("a clone from a missing branch")
	}
	write(t, work, "w.txt", "worker\n")
	if _, err := Commit(work, "work"); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "result.bundle")
	if err := Result(work, first, out); err != nil {
		t.Fatal(err)
	}

	// The owner, in a clone that lacks the base: it is fetched from the remote.
	owner := t.TempDir()
	g(t, owner, "init", "--quiet")
	if err := FetchRemoteCommit(ctx, owner, url, first, "t1"); err != nil {
		t.Fatal(err)
	}
	got, err := Fetch(owner, "", out, "t1")
	if err != nil || got.Replayed {
		t.Fatalf("fetch: %+v %v", got, err)
	}
	if file := g(t, owner, "show", "imece/t1:w.txt"); file != "worker" {
		t.Fatalf("w.txt: %q", file)
	}
	if parent := g(t, owner, "rev-parse", "imece/t1~1"); parent != first {
		t.Fatalf("the result does not sit on the base: %s", parent)
	}

	// A cancelled clone leaves nothing behind.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	gone := filepath.Join(t.TempDir(), "repo")
	if err := CloneRemote(cctx, url, head, false, gone, ""); err == nil {
		t.Fatal("a cancelled clone succeeded")
	}
	if _, err := os.Stat(gone); err == nil {
		t.Fatal("a cancelled clone left its directory")
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(gone), ".clone-*")); len(left) != 0 {
		t.Fatalf("temporary clones left: %v", left)
	}
}

func TestOnRemoteAndRemoteURL(t *testing.T) {
	need(t)
	localRemotes(t)
	src := newRepo(t)
	clone := filepath.Join(t.TempDir(), "c")
	if _, err := (cmd{}).git("-c", "protocol.file.allow=always", "clone", "--quiet", "file://"+filepath.ToSlash(src), clone); err != nil {
		t.Fatal(err)
	}
	if u, err := RemoteURL(clone); err != nil || !strings.HasPrefix(u, "file://") {
		t.Fatalf("remote url: %s %v", u, err)
	}
	head := g(t, clone, "rev-parse", "HEAD")
	if !OnRemote(clone, head) {
		t.Fatal("a pushed commit is not on the remote")
	}
	write(t, clone, "local.txt", "x")
	g(t, clone, "add", ".")
	g(t, clone, "commit", "--quiet", "-m", "local only")
	if OnRemote(clone, g(t, clone, "rev-parse", "HEAD")) {
		t.Fatal("an unpushed commit is on the remote")
	}
	if _, err := RemoteURL(newRepo(t)); err == nil {
		t.Fatal("a repository without a remote has a URL")
	}
}

// A clone with a push branch: plain git pull and git push reach origin, push
// goes only to that branch, and the base branch can be pulled too.
func TestCloneRemotePushAndPull(t *testing.T) {
	need(t)
	localRemotes(t)
	ctx := context.Background()
	server := filepath.Join(t.TempDir(), "server.git")
	g(t, t.TempDir(), "init", "--quiet", "--bare", server)
	url := "file://" + filepath.ToSlash(server)
	owner := filepath.Join(t.TempDir(), "owner")
	g(t, t.TempDir(), "-c", "protocol.file.allow=always", "clone", "--quiet", url, owner)
	write(t, owner, "a.txt", "one\n")
	g(t, owner, "add", ".")
	g(t, owner, "commit", "--quiet", "-m", "first")
	g(t, owner, "-c", "protocol.file.allow=always", "push", "--quiet", "origin", "HEAD:trunk")
	base := g(t, owner, "rev-parse", "HEAD")

	if err := CloneRemote(ctx, url, base, true, filepath.Join(t.TempDir(), "x"), "-bad"); err == nil {
		t.Fatal("a bad push branch was taken")
	}
	work := filepath.Join(t.TempDir(), "repo")
	if err := CloneRemote(ctx, url, base, true, work, "imece/work"); err != nil {
		t.Fatal(err)
	}
	if hooks := g(t, work, "config", "core.hooksPath"); hooks != os.DevNull {
		t.Fatalf("hooks path: %q", hooks)
	}
	write(t, work, "w.txt", "worker\n")
	if _, err := Commit(work, "work"); err != nil {
		t.Fatal(err)
	}
	g(t, work, "push", "--quiet")
	if got := g(t, server, "rev-parse", "imece/work"); got != g(t, work, "rev-parse", "HEAD") {
		t.Fatalf("the push branch is at %s", got)
	}
	if got := g(t, server, "rev-parse", "trunk"); got != base {
		t.Fatal("a plain push moved the base branch")
	}

	// Others push to both branches; the worker pulls both.
	write(t, owner, "b.txt", "base moved\n")
	g(t, owner, "add", ".")
	g(t, owner, "commit", "--quiet", "-m", "base moved")
	g(t, owner, "-c", "protocol.file.allow=always", "push", "--quiet", "origin", "HEAD:trunk")
	other := filepath.Join(t.TempDir(), "other")
	g(t, t.TempDir(), "-c", "protocol.file.allow=always", "clone", "--quiet", "--branch", "imece/work", url, other)
	write(t, other, "c.txt", "other worker\n")
	g(t, other, "add", ".")
	g(t, other, "commit", "--quiet", "-m", "other")
	g(t, other, "-c", "protocol.file.allow=always", "push", "--quiet")
	g(t, work, "pull", "--quiet")
	g(t, work, "pull", "--quiet", "--no-edit", "origin", "trunk")
	for _, f := range []string{"b.txt", "c.txt", "w.txt"} {
		if _, err := os.Stat(filepath.Join(work, f)); err != nil {
			t.Fatalf("%s after the pulls: %v", f, err)
		}
	}
	g(t, work, "push", "--quiet")

	// The result is still measured from the base.
	out := filepath.Join(t.TempDir(), "result.bundle")
	if err := Result(work, base, out); err != nil {
		t.Fatal(err)
	}

	if b := UpstreamBranch(owner, "", url); b != "trunk" && b != "" {
		t.Fatalf("upstream of the owner's HEAD: %q", b)
	}
	if b := UpstreamBranch(owner, "origin/trunk", url); b != "trunk" {
		t.Fatalf("upstream of origin/trunk: %q", b)
	}
	if b := UpstreamBranch(owner, "origin/trunk", "https://example.com/other.git"); b != "" {
		t.Fatalf("a branch of another remote: %q", b)
	}
}

func TestCheckBranch(t *testing.T) {
	for _, ok := range []string{"main", "feature/x", "imece/abc-1", "v1.2_rc"} {
		if err := CheckBranch(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-f", "a..b", "a//b", "a/", "a.", "x.lock", "a/.b", "HEAD", "a b", "a~1", "a^", "a:b", "@{u}", "a\\b", "/a"} {
		if err := CheckBranch(bad); err == nil {
			t.Errorf("%q was allowed", bad)
		}
	}
}
