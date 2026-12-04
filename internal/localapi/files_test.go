package localapi_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"imece/internal/localapi"
	"imece/internal/node"
	"imece/internal/proto"
	"imece/internal/testnet"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "user.name=t", "-c", "user.email=t@example.com",
		"-c", "commit.gpgsign=false", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCodeTaskEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	nw := testnet.New(t)
	owner, worker := nw.Founder, nw.Join("worker", nw.Founder)
	ctx := context.Background()

	repo := t.TempDir()
	git(t, repo, "init", "-q")
	write(t, filepath.Join(repo, "a.txt"), "one\n")
	write(t, filepath.Join(repo, "docs", "b.txt"), "doc\n")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-q", "-m", "first")
	head := git(t, repo, "rev-parse", "HEAD")

	task, err := owner.Client.PostWith(ctx, localapi.PostRequest{
		NewTask: localapi.NewTask{TaskSpec: specOf("change a", "Add a line to a.txt.")},
		Repo:    &localapi.RepoArg{Dir: repo, Base: "HEAD", Scope: "snapshot"},
		Files:   []localapi.FileArg{{Path: write(t, filepath.Join(t.TempDir(), "n.md"), "notes"), Name: "notes/n.md"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if task.Scope != "snapshot" || len(task.Inputs) != 2 || !strings.HasPrefix(task.Body, "Add a line to a.txt.\n\nimece-base: ") {
		t.Fatalf("posted task: %+v", task)
	}

	job, err := worker.Client.Next(ctx, nil, 5)
	if err != nil || job == nil {
		t.Fatalf("next: %+v %v", job, err)
	}
	in, err := worker.Client.Inputs(ctx, job.Owner, task.ID)
	if err != nil || in.RepoDir == "" || len(in.Base) != 40 {
		t.Fatalf("inputs: %+v %v", in, err)
	}
	if got, _ := os.ReadFile(filepath.Join(in.InputsDir, "notes", "n.md")); string(got) != "notes" {
		t.Fatalf("plain input: %q", got)
	}
	if again, err := worker.Client.Inputs(ctx, job.Owner, task.ID); err != nil || again.RepoDir != in.RepoDir {
		t.Fatalf("inputs twice: %+v %v", again, err)
	}
	if got := git(t, in.RepoDir, "show", "HEAD:a.txt"); got != "one" {
		t.Fatalf("worker checkout: %q", got)
	}
	write(t, filepath.Join(in.RepoDir, "a.txt"), "one\ntwo\n")
	git(t, in.RepoDir, "add", ".")
	git(t, in.RepoDir, "commit", "-q", "-m", "second")

	report := write(t, filepath.Join(t.TempDir(), "report.md"), "all good")
	if _, err := worker.Client.SubmitWith(ctx, job.Owner, task.ID, localapi.SubmitRequest{
		Result: node.Result{Summary: "changed a.txt"},
		Files:  []localapi.FileArg{{Path: report}},
		Repo:   &localapi.WorkRepo{Dir: in.RepoDir}, // the base comes from the task's text
	}); err != nil {
		t.Fatal(err)
	}

	got, err := owner.Client.Task(ctx, task.ID)
	if err != nil || got.Status != "submitted" {
		t.Fatalf("owner's task: %+v %v", got, err)
	}
	fetched, err := owner.Client.Fetch(ctx, task.ID, repo)
	ref := fetched.Ref
	if err != nil || ref != "refs/heads/imece/"+task.ID || !fetched.Replayed {
		t.Fatalf("fetch: %+v %v", fetched, err)
	}
	if got := git(t, repo, "show", ref+":a.txt"); got != "one\ntwo" {
		t.Fatalf("the fetched tree's a.txt: %q", got)
	}
	if got := git(t, repo, "show", ref+":docs/b.txt"); got != "doc" {
		t.Fatalf("the fetched tree's docs/b.txt: %q", got)
	}
	if git(t, repo, "rev-parse", "HEAD") != head {
		t.Fatal("the owner's checked-out branch moved")
	}
	out := filepath.Join(t.TempDir(), "out")
	files, err := owner.Client.Export(ctx, task.ID, out)
	if err != nil || len(files) != 2 {
		t.Fatalf("export: %v %v", files, err)
	}
	if body, _ := os.ReadFile(filepath.Join(out, "report.md")); string(body) != "all good" {
		t.Fatalf("exported report: %q", body)
	}
	if f, err := owner.Client.Output(ctx, task.ID, "report.md"); err != nil || string(f.Body) != "all good" || !strings.HasPrefix(f.Type, "text/plain") {
		t.Fatalf("output report.md: %q %q %v", f.Body, f.Type, err)
	}
	for _, name := range []string{localapi.ResultBundle, "missing.txt", ""} {
		if _, err := owner.Client.Output(ctx, task.ID, name); err == nil {
			t.Fatalf("output %q: no error", name)
		}
	}
	if _, err := owner.Client.Accept(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
}

func TestFullScopeAndFilesScope(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	nw := testnet.New(t)
	owner := nw.Founder
	ctx := context.Background()
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	write(t, filepath.Join(repo, "src", "x.go"), "package x\n")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-q", "-m", "first")
	head := git(t, repo, "rev-parse", "HEAD")

	full, err := owner.Client.PostWith(ctx, localapi.PostRequest{
		NewTask: localapi.NewTask{TaskSpec: specOf("full", "")}, Repo: &localapi.RepoArg{Dir: repo, Scope: "full"}})
	if err != nil || !strings.HasSuffix(full.Body, "imece-base: "+head) {
		t.Fatalf("full: %+v %v", full, err)
	}
	files, err := owner.Client.PostWith(ctx, localapi.PostRequest{
		NewTask: localapi.NewTask{TaskSpec: specOf("files", "")}, Repo: &localapi.RepoArg{Dir: repo, Scope: "files", Paths: []string{"src"}}})
	if err != nil || files.Scope != "files" || len(files.Inputs) != 1 || files.Inputs[0].Name != "src/x.go" {
		t.Fatalf("files: %+v %v", files, err)
	}
	if _, err := owner.Client.PostWith(ctx, localapi.PostRequest{
		NewTask: localapi.NewTask{TaskSpec: specOf("bad", "")}, Repo: &localapi.RepoArg{Dir: repo, Scope: "files"}}); !isStatus(err, 400) {
		t.Fatalf("files scope without paths: %v", err)
	}
	if _, err := owner.Client.PostWith(ctx, localapi.PostRequest{
		NewTask: localapi.NewTask{TaskSpec: specOf("bad", "")}, Files: []localapi.FileArg{{Path: filepath.Join(repo, "nope")}}}); !isStatus(err, 400) {
		t.Fatalf("a missing file: %v", err)
	}
	if _, err := owner.Client.Fetch(ctx, files.ID, repo); err == nil {
		t.Fatal("fetch on a task with no result")
	}
}

func TestAcceptRefusesAMissingOutputThroughTheAPI(t *testing.T) {
	nw := testnet.New(t)
	owner, worker := nw.Founder, nw.Join("worker", nw.Founder)
	ctx := context.Background()
	task, _ := owner.Client.Post(ctx, localapi.NewTask{TaskSpec: specOf("t", "")})
	job, err := worker.Client.Next(ctx, nil, 5)
	if err != nil || job == nil {
		t.Fatal(job, err)
	}
	res := node.Result{Summary: "done"}
	res.Outputs = append(res.Outputs, ghostRef("ghost.txt"))
	if _, err := worker.Client.Submit(ctx, job.Owner, task.ID, res); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Client.Accept(ctx, task.ID); !isStatus(err, 409) || !strings.Contains(err.Error(), "ghost.txt") {
		t.Fatalf("accept: %v", err)
	}
	if got, _ := owner.Client.Task(ctx, task.ID); got.Status != "submitted" {
		t.Fatalf("status %s", got.Status)
	}
}

func ghostRef(name string) proto.BlobRef {
	return proto.BlobRef{Name: name, SHA256: strings.Repeat("ab", 32), Size: 3}
}

func TestReopenKeepsTheBaseLine(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	nw := testnet.New(t)
	owner, worker := nw.Founder, nw.Join("worker", nw.Founder)
	ctx := context.Background()
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	write(t, filepath.Join(repo, "a.txt"), "one\n")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-q", "-m", "first")
	task, err := owner.Client.PostWith(ctx, localapi.PostRequest{NewTask: localapi.NewTask{TaskSpec: specOf("t", "old text")}, Repo: &localapi.RepoArg{Dir: repo}})
	if err != nil {
		t.Fatal(err)
	}
	job, err := worker.Client.Next(ctx, nil, 5)
	if err != nil || job == nil {
		t.Fatal(job, err)
	}
	if err := worker.Client.Block(ctx, job.Owner, task.ID, "which file?"); err != nil {
		t.Fatal(err)
	}
	body := "a.txt, please"
	if err := owner.Client.Reopen(ctx, task.ID, &body); err != nil {
		t.Fatal(err)
	}
	got, _ := owner.Client.Task(ctx, task.ID)
	if !strings.HasPrefix(got.Body, "a.txt, please\n\nimece-base: ") || got.Status != "open" {
		t.Fatalf("after reopen: %q %s", got.Body, got.Status)
	}
}

// The dashboard's post: files uploaded as bytes, and a report, whose text
// ends with the fixed steps above the lines of its repository.
func TestUploadAndReport(t *testing.T) {
	nw := testnet.New(t)
	owner, worker := nw.Founder, nw.Join("worker", nw.Founder)
	ctx := context.Background()

	ref, err := owner.Client.Upload(ctx, "shot.png", []byte("png bytes"))
	if err != nil || ref.Name != "shot.png" || ref.Size != 9 {
		t.Fatalf("upload: %+v %v", ref, err)
	}
	if _, err := owner.Client.Upload(ctx, "../x", []byte("x")); !isStatus(err, 400) {
		t.Fatalf("upload with a bad name: %v", err)
	}
	task, err := owner.Client.PostWith(ctx, localapi.PostRequest{
		NewTask: localapi.NewTask{TaskSpec: proto.TaskSpec{Title: "shop", Body: "The shop button does nothing.\n", Inputs: []proto.BlobRef{ref}}},
		Report:  true,
		Repo:    &localapi.RepoArg{URL: "https://example.com/team/game.git", Tip: true, Branch: "imece/report-shop"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "The shop button does nothing.\n\n" + localapi.ReportSteps + "\n\nimece-branch: imece/report-shop\nimece-remote: https://example.com/team/game.git\nimece-base: tip"
	if task.Body != want {
		t.Fatalf("the report's text:\n%s", task.Body)
	}
	// The uploaded file reaches the worker as an input.
	plain, err := owner.Client.Post(ctx, localapi.NewTask{TaskSpec: proto.TaskSpec{Title: "look", Inputs: []proto.BlobRef{ref}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.Client.Cancel(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	job, err := worker.Client.Next(ctx, nil, 5)
	if err != nil || job == nil || job.Grant.Task.ID != plain.ID {
		t.Fatal(job, err)
	}
	in, err := worker.Client.Inputs(ctx, job.Owner, plain.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(in.InputsDir, "shot.png")); string(got) != "png bytes" {
		t.Fatalf("the uploaded input: %q", got)
	}
}
