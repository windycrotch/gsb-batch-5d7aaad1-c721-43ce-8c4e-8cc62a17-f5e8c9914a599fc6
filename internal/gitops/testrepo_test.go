package gitops_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

type testRepo struct {
	Bare string
	Seed string
}

func newTestRepo(t *testing.T) testRepo {
	t.Helper()

	base := t.TempDir()
	bare := filepath.Join(base, "remote.git")
	seed := filepath.Join(base, "seed")

	runGit(t, base, "init", "--bare", "--initial-branch=main", bare)
	runGit(t, base, "init", "--initial-branch=main", seed)
	runGit(t, seed, "config", "user.name", "RepoHerder Test")
	runGit(t, seed, "config", "user.email", "repoherder@example.invalid")
	writeTestFile(t, filepath.Join(seed, "file.txt"), "one")
	runGit(t, seed, "add", ".")
	runGit(t, seed, "commit", "-m", "Initial commit")
	runGit(t, seed, "remote", "add", "origin", bare)
	runGit(t, seed, "push", "-u", "origin", "main")

	return testRepo{Bare: bare, Seed: seed}
}

func (r testRepo) commit(t *testing.T, content, message string) {
	t.Helper()
	writeTestFile(t, filepath.Join(r.Seed, "file.txt"), content)
	runGit(t, r.Seed, "add", ".")
	runGit(t, r.Seed, "commit", "-m", message)
	runGit(t, r.Seed, "push", "origin", "main")
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()

	command := exec.Command("git", args...)
	if dir != "" {
		command.Dir = dir
	}
	command.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=RepoHerder Test",
		"GIT_AUTHOR_EMAIL=repoherder@example.invalid",
		"GIT_COMMITTER_NAME=RepoHerder Test",
		"GIT_COMMITTER_EMAIL=repoherder@example.invalid",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_GLOBAL=/dev/null",
	)

	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, output)
	}
	return string(output)
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}
