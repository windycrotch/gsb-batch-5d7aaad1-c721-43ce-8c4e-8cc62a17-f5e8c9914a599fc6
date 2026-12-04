package mcp_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"imece/internal/gitx"
	"imece/internal/localapi"
	"imece/internal/node"
	"imece/internal/testnet"
)

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func put(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// A code task: the owner posts it with the tools; the worker, as the app's
// agent does, takes it, commits in the clone and submits through the local
// API; the owner fetches the commits with the tools.
func TestCodeTaskThroughTheTools(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	nw := testnet.New(t)
	owner := start(t, nw.Founder)
	w := nw.Join("worker", nw.Founder)

	repo := t.TempDir()
	gitRun(t, repo, "init", "-q")
	put(t, filepath.Join(repo, "a.txt"), "one\n")
	gitRun(t, repo, "add", ".")
	gitRun(t, repo, "commit", "-q", "-m", "first")
	notes := put(t, filepath.Join(t.TempDir(), "n.md"), "notes")

	text := owner.tool("imece_post", map[string]any{"title": "edit a", "body": "add a line",
		"repo":  map[string]any{"dir": repo, "scope": "snapshot"},
		"files": []map[string]any{{"path": notes, "name": "notes/n.md"}}})
	id := idPattern.FindStringSubmatch(text)[1]
	if !strings.Contains(text, "2 input file(s)") {
		t.Fatalf("post: %s", text)
	}

	ownerKey := nw.Founder.Key()
	take(t, w, id)
	in, err := w.Client.Inputs(ctx, ownerKey, id)
	if err != nil || in.RepoDir == "" || in.Base == "" {
		t.Fatalf("inputs: %+v %v", in, err)
	}
	work := in.RepoDir
	if got, _ := os.ReadFile(filepath.Join(in.InputsDir, "notes", "n.md")); string(got) != "notes" {
		t.Fatalf("input not downloaded: %q", got)
	}
	if _, err := w.Client.Commit(ctx, ownerKey, id, "second"); err == nil || !strings.Contains(err.Error(), "nothing to commit") {
		t.Fatalf("a commit with no change: %v", err)
	}
	put(t, filepath.Join(work, "a.txt"), "one\ntwo\n")
	if c, err := w.Client.Commit(ctx, ownerKey, id, "second"); err != nil || len(c.Files) != 1 || c.Files[0] != "a.txt" {
		t.Fatalf("commit: %+v %v", c, err)
	}
	if msg := gitRun(t, work, "log", "-1", "--format=%an|%s"); msg != "imece worker|second" {
		t.Fatalf("the commit: %q", msg)
	}
	report := put(t, filepath.Join(t.TempDir(), "report.md"), "report")
	if _, err := w.Client.SubmitWith(ctx, ownerKey, id, localapi.SubmitRequest{Result: node.Result{Summary: "done"},
		Repo: &localapi.WorkRepo{Dir: work, Base: in.Base}, Files: []localapi.FileArg{{Path: report}}}); err != nil {
		t.Fatal(err)
	}

	res := owner.tool("imece_results", nil)
	if !strings.Contains(res, "result.bundle") || !strings.Contains(res, "report.md") {
		t.Fatalf("results: %s", res)
	}
	got := owner.tool("imece_fetch", map[string]any{"id": id, "repo": repo})
	if !strings.Contains(got, "refs/heads/imece/"+id) {
		t.Fatalf("fetch: %s", got)
	}
	if file := gitRun(t, repo, "show", "refs/heads/imece/"+id+":a.txt"); file != "one\ntwo" {
		t.Fatalf("fetched a.txt: %q", file)
	}
	dir := filepath.Join(t.TempDir(), "out")
	if got := owner.tool("imece_outputs", map[string]any{"id": id, "dir": dir}); !strings.Contains(got, "report.md") {
		t.Fatalf("outputs: %s", got)
	}
	owner.tool("imece_accept", map[string]any{"id": id})
	if _, err := w.Client.Commit(ctx, ownerKey, id, "third"); err == nil || !strings.Contains(err.Error(), "no such running job") {
		t.Fatalf("a commit after the job ended: %v", err)
	}
}

func TestCommitNeedsARepository(t *testing.T) {
	nw := testnet.New(t)
	owner := start(t, nw.Founder)
	w := nw.Join("worker", nw.Founder)
	id := idPattern.FindStringSubmatch(owner.tool("imece_post", map[string]any{"title": "no code"}))[1]
	take(t, w, id)
	if _, err := w.Client.Commit(context.Background(), nw.Founder.Key(), id, "x"); err == nil || !strings.Contains(err.Error(), "no repository clone") {
		t.Fatalf("commit without a repository: %v", err)
	}
}

// A code task whose repository is on a server: the worker's node clones it
// from there, the commits come back as usual.
func TestRemoteCodeTask(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	old := gitx.RemoteProtocols
	gitx.RemoteProtocols = append([]string{"file"}, old...)
	t.Cleanup(func() { gitx.RemoteProtocols = old })

	ctx := context.Background()
	nw := testnet.New(t)
	owner := start(t, nw.Founder)
	w := nw.Join("worker", nw.Founder)

	// "The server": a bare repository, and the owner's clone of it.
	server := filepath.Join(t.TempDir(), "server.git")
	gitRun(t, t.TempDir(), "init", "-q", "--bare", server)
	url := "file://" + filepath.ToSlash(server)
	mine := filepath.Join(t.TempDir(), "mine")
	gitRun(t, t.TempDir(), "-c", "protocol.file.allow=always", "clone", "-q", url, mine)
	put(t, filepath.Join(mine, "a.txt"), "one\n")
	gitRun(t, mine, "add", ".")
	gitRun(t, mine, "commit", "-q", "-m", "first")
	gitRun(t, mine, "-c", "protocol.file.allow=always", "push", "-q", "origin", "HEAD")
	base := gitRun(t, mine, "rev-parse", "HEAD")

	// An unpushed commit cannot be cloned by the worker; a password must not go into a card.
	put(t, filepath.Join(mine, "local.txt"), "x")
	gitRun(t, mine, "add", ".")
	gitRun(t, mine, "commit", "-q", "-m", "local")
	if text, isErr := owner.toolRaw("imece_post", map[string]any{"title": "t", "repo": map[string]any{"dir": mine, "remote": true}}); !isErr || !strings.Contains(text, "push it first") {
		t.Fatalf("an unpushed base: %q %v", text, isErr)
	}
	if text, isErr := owner.toolRaw("imece_post", map[string]any{"title": "t", "repo": map[string]any{"url": "https://me:hunter2@example.com/r.git"}}); !isErr || !strings.Contains(text, "password") {
		t.Fatalf("a URL with a password: %q %v", text, isErr)
	}

	text := owner.tool("imece_post", map[string]any{"title": "edit a", "body": "Add a line to a.txt.",
		"repo": map[string]any{"dir": mine, "remote": true, "base": base, "branch": "imece/edit-a"}})
	id := idPattern.FindStringSubmatch(text)[1]
	if strings.Contains(text, "1 input") {
		t.Fatalf("a remote repository travelled as an input: %s", text)
	}

	job := take(t, w, id)
	if !strings.Contains(job.Grant.Task.Body, "imece-remote: "+url) {
		t.Fatalf("the task does not name the remote:\n%s", job.Grant.Task.Body)
	}
	ownerKey := nw.Founder.Key()
	in, err := w.Client.Inputs(ctx, ownerKey, id)
	if err != nil || in.Base != base || in.Remote != url || in.Branch != "imece/edit-a" {
		t.Fatalf("inputs: %+v %v", in, err)
	}
	work := in.RepoDir
	if n := gitRun(t, work, "rev-list", "--count", "HEAD"); n != "1" {
		t.Fatalf("a snapshot clone should be shallow: %s commits", n)
	}
	put(t, filepath.Join(work, "a.txt"), "one\ntwo\n")
	if _, err := w.Client.Commit(ctx, ownerKey, id, "second"); err != nil {
		t.Fatal(err)
	}
	gitRun(t, work, "push", "-q")
	if got := gitRun(t, server, "rev-parse", "imece/edit-a"); got != gitRun(t, work, "rev-parse", "HEAD") {
		t.Fatalf("the worker's push is not on the server: %s", got)
	}
	if _, err := w.Client.SubmitWith(ctx, ownerKey, id, localapi.SubmitRequest{Result: node.Result{Summary: "done"}, Repo: &localapi.WorkRepo{Dir: work}}); err != nil {
		t.Fatal(err)
	}

	// A fresh repository of the owner's lacks the base: it comes from the server.
	fresh := t.TempDir()
	gitRun(t, fresh, "init", "-q")
	if got := owner.tool("imece_fetch", map[string]any{"id": id, "repo": fresh}); !strings.Contains(got, "refs/heads/imece/"+id) {
		t.Fatalf("fetch: %s", got)
	}
	if file := gitRun(t, fresh, "show", "imece/"+id+":a.txt"); file != "one\ntwo" {
		t.Fatalf("a.txt: %q", file)
	}
	if parent := gitRun(t, fresh, "rev-parse", "imece/"+id+"~1"); parent != base {
		t.Fatalf("the result does not sit on the base: %s", parent)
	}
	owner.tool("imece_accept", map[string]any{"id": id})
}

// A tip task: the owner has no git and no access to the repository, so it
// pins no base. The worker starts from the head of the branch when it clones,
// and the result still sits on that commit.
func TestRemoteTipTask(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	old := gitx.RemoteProtocols
	gitx.RemoteProtocols = append([]string{"file"}, old...)
	t.Cleanup(func() { gitx.RemoteProtocols = old })

	ctx := context.Background()
	nw := testnet.New(t)
	owner := start(t, nw.Founder)
	w := nw.Join("worker", nw.Founder)

	server := filepath.Join(t.TempDir(), "server.git")
	gitRun(t, t.TempDir(), "init", "-q", "--bare", server)
	url := "file://" + filepath.ToSlash(server)
	dev := filepath.Join(t.TempDir(), "dev")
	gitRun(t, t.TempDir(), "-c", "protocol.file.allow=always", "clone", "-q", url, dev)
	put(t, filepath.Join(dev, "a.txt"), "one\n")
	gitRun(t, dev, "add", ".")
	gitRun(t, dev, "commit", "-q", "-m", "first")
	gitRun(t, dev, "-c", "protocol.file.allow=always", "push", "-q", "origin", "HEAD:refs/heads/develop")

	// tip goes with url only, and base must name a branch.
	if text, isErr := owner.toolRaw("imece_post", map[string]any{"title": "t", "repo": map[string]any{"dir": dev, "remote": true, "tip": true}}); !isErr || !strings.Contains(text, "url only") {
		t.Fatalf("tip with dir: %q %v", text, isErr)
	}
	if text, isErr := owner.toolRaw("imece_post", map[string]any{"title": "t", "repo": map[string]any{"url": url, "tip": true, "base": "a..b"}}); !isErr || !strings.Contains(text, "branch") {
		t.Fatalf("tip with a bad base: %q %v", text, isErr)
	}

	// The owner's node runs no git for a tip task.
	path := os.Getenv("PATH")
	t.Setenv("PATH", "")
	text := owner.tool("imece_post", map[string]any{"title": "edit a", "body": "Add a line to a.txt.", "report": true,
		"repo": map[string]any{"url": url, "tip": true, "base": "develop", "branch": "imece/report-a"}})
	t.Setenv("PATH", path)
	id := idPattern.FindStringSubmatch(text)[1]

	// A commit lands after the post: the worker starts from it.
	put(t, filepath.Join(dev, "a.txt"), "one\nlater\n")
	gitRun(t, dev, "commit", "-q", "-am", "later")
	gitRun(t, dev, "-c", "protocol.file.allow=always", "push", "-q", "origin", "HEAD:refs/heads/develop")
	tip := gitRun(t, dev, "rev-parse", "HEAD")

	job := take(t, w, id)
	if !strings.HasSuffix(job.Grant.Task.Body, "imece-remote: "+url+"\nimece-base: tip") || !strings.Contains(job.Grant.Task.Body, "imece-base-branch: develop") ||
		!strings.Contains(job.Grant.Task.Body, localapi.ReportSteps) {
		t.Fatalf("the task's lines:\n%s", job.Grant.Task.Body)
	}
	ownerKey := nw.Founder.Key()
	in, err := w.Client.Inputs(ctx, ownerKey, id)
	if err != nil || in.Base != tip || in.BaseBranch != "develop" || in.Branch != "imece/report-a" {
		t.Fatalf("inputs: %+v %v (tip %s)", in, err, tip)
	}
	if again, err := w.Client.Inputs(ctx, ownerKey, id); err != nil || again.Base != tip {
		t.Fatalf("inputs twice: %+v %v", again, err)
	}
	put(t, filepath.Join(in.RepoDir, "a.txt"), "one\nlater\ntwo\n")
	if _, err := w.Client.Commit(ctx, ownerKey, id, "second"); err != nil {
		t.Fatal(err)
	}
	gitRun(t, in.RepoDir, "push", "-q")
	if got := gitRun(t, server, "rev-parse", "imece/report-a"); got != gitRun(t, in.RepoDir, "rev-parse", "HEAD") {
		t.Fatalf("the new branch is not on the server: %s", got)
	}
	// No base in the request: the clone knows it.
	if _, err := w.Client.SubmitWith(ctx, ownerKey, id, localapi.SubmitRequest{Result: node.Result{Summary: "done"}, Repo: &localapi.WorkRepo{Dir: in.RepoDir}}); err != nil {
		t.Fatal(err)
	}

	// An owner with git can still fetch it: the bundle names its base.
	fresh := t.TempDir()
	gitRun(t, fresh, "init", "-q")
	if got := owner.tool("imece_fetch", map[string]any{"id": id, "repo": fresh}); !strings.Contains(got, "refs/heads/imece/"+id) {
		t.Fatalf("fetch: %s", got)
	}
	if parent := gitRun(t, fresh, "rev-parse", "imece/"+id+"~1"); parent != tip {
		t.Fatalf("the result does not sit on the tip: %s", parent)
	}
	// A reopen with a new text keeps the tip lines.
	owner.tool("imece_reject", map[string]any{"id": id, "reason": "Add a test."})
	owner.tool("imece_cancel", map[string]any{"id": id})
	owner.tool("imece_reopen", map[string]any{"id": id, "body": "Add a line to a.txt. Add a test."})
	got, err := nw.Founder.Client.Task(ctx, id)
	if err != nil || !strings.HasSuffix(got.Body, "imece-remote: "+url+"\nimece-base: tip") || !strings.Contains(got.Body, "imece-branch: imece/report-a") {
		t.Fatalf("the reopened text: %q %v", got.Body, err)
	}
}
