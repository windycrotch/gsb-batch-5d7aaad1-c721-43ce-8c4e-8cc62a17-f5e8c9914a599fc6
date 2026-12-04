package main

import (
	"context"
	"encoding/json"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"

	"imece/internal/testnet"
)

func TestParseFile(t *testing.T) {
	cases := []struct{ in, path, name string }{
		{"a.txt", "a.txt", ""},
		{"a.txt:docs/a.txt", "a.txt", "docs/a.txt"},
		{`C:\dir\a.txt`, `C:\dir\a.txt`, ""},
		{"C:/dir/a.txt", "C:/dir/a.txt", ""},
		{`C:\dir\a.txt:n.txt`, `C:\dir\a.txt`, "n.txt"},
		{"dir/a:b.txt", "dir/a", "b.txt"},
	}
	for _, c := range cases {
		if got := parseFile(c.in); got.Path != c.path || got.Name != c.name {
			t.Errorf("parseFile(%q) = %+v, want %q %q", c.in, got, c.path, c.name)
		}
	}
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

func taskID(t *testing.T, out string) string {
	t.Helper()
	var task struct{ ID string }
	if err := json.Unmarshal([]byte(out), &task); err != nil || task.ID == "" {
		t.Fatalf("no task in %q: %v", out, err)
	}
	return task.ID
}

func TestFilesThroughTheCommands(t *testing.T) {
	nw := testnet.New(t)
	w := nw.Join("worker", nw.Founder)
	od, wd := "--dir="+nw.Founder.Dir, "--dir="+w.Dir
	spec := write(t, filepath.Join(t.TempDir(), "spec.md"), "the spec")

	code, out, msg := exec(t, "post", "read it", od, "--file", spec+":docs/spec.md", "--json")
	if code != 0 {
		t.Fatalf("post: %d %s", code, msg)
	}
	id := taskID(t, out)
	if code, _, msg := exec(t, "post", "x", od, "--base", "main"); code != 2 || !strings.Contains(msg, "--repo") {
		t.Fatalf("--base without --repo: %d %q", code, msg)
	}
	job, err := w.Client.Next(context.Background(), nil, 5)
	if err != nil || job == nil {
		t.Fatalf("next: %+v %v", job, err)
	}
	owner := string(job.Owner)
	code, out, msg = exec(t, "inputs", owner, id, wd)
	if code != 0 {
		t.Fatalf("inputs: %d %s", code, msg)
	}
	dir := strings.Split(strings.TrimSpace(out), "\n")[0]
	if got, _ := os.ReadFile(filepath.Join(dir, "docs", "spec.md")); string(got) != "the spec" {
		t.Fatalf("input in %q: %q", dir, got)
	}
	report := write(t, filepath.Join(t.TempDir(), "report.md"), "the report")
	if code, _, msg := exec(t, "submit", owner, id, wd, "--file", report); code != 2 || !strings.Contains(msg, "--summary") {
		t.Fatalf("submit without a summary: %d %q", code, msg)
	}
	if code, _, msg := exec(t, "submit", owner, id, wd, "--summary", "done", "--file", report+":out/report.md"); code != 0 {
		t.Fatalf("submit: %d %s", code, msg)
	}
	to := filepath.Join(t.TempDir(), "out")
	if code, out, msg := exec(t, "outputs", id, od, "--to", to); code != 0 || !strings.Contains(out, "report.md") {
		t.Fatalf("outputs: %d %q %s", code, out, msg)
	}
	if got, _ := os.ReadFile(filepath.Join(to, "out", "report.md")); string(got) != "the report" {
		t.Fatalf("exported: %q", got)
	}
	if code, _, msg := exec(t, "accept", id, od); code != 0 {
		t.Fatalf("accept: %d %s", code, msg)
	}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := osexec.Command("git", append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestCodeTaskThroughTheCommands(t *testing.T) {
	if _, err := osexec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	nw := testnet.New(t)
	w := nw.Join("worker", nw.Founder)
	od, wd := "--dir="+nw.Founder.Dir, "--dir="+w.Dir
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q")
	write(t, filepath.Join(repo, "a.txt"), "one\n")
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "commit", "-q", "-m", "first")

	code, out, msg := exec(t, "post", "edit", od, "--repo", repo, "--json")
	if code != 0 {
		t.Fatalf("post --repo: %d %s", code, msg)
	}
	id := taskID(t, out)
	job, err := w.Client.Next(context.Background(), nil, 5)
	if err != nil || job == nil {
		t.Fatalf("next: %+v %v", job, err)
	}
	owner := string(job.Owner)
	_, out, _ = exec(t, "inputs", owner, id, wd, "--json")
	var in struct {
		RepoDir string `json:"repo_dir"`
		Base    string `json:"base"`
	}
	if err := json.Unmarshal([]byte(out), &in); err != nil || in.RepoDir == "" || in.Base == "" {
		t.Fatalf("inputs --json: %q %v", out, err)
	}
	write(t, filepath.Join(in.RepoDir, "a.txt"), "one\ntwo\n")
	gitIn(t, in.RepoDir, "add", ".")
	gitIn(t, in.RepoDir, "commit", "-q", "-m", "second")
	if code, _, msg := exec(t, "submit", owner, id, wd, "--summary", "done", "--repo", in.RepoDir, "--base", in.Base); code != 0 {
		t.Fatalf("submit --repo: %d %s", code, msg)
	}
	code, out, msg = exec(t, "fetch", id, od, "--repo", repo)
	if ref := strings.TrimSpace(out); code != 0 || ref != "refs/heads/imece/"+id {
		t.Fatalf("fetch: %d %q %s", code, out, msg)
	}
	if got := gitIn(t, repo, "show", "refs/heads/imece/"+id+":a.txt"); got != "one\ntwo" {
		t.Fatalf("fetched a.txt: %q", got)
	}
}
