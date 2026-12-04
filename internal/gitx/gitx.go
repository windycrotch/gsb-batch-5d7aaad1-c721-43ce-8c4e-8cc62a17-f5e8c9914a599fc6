// Package gitx moves code between nodes as git bundles. It runs the git
// binary with an argument list (never a shell) and never changes the
// repository it reads from, except Fetch, which adds refs under refs/heads/
// imece/ and refs/imece/ of the owner's repository.
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ErrNoGit is returned when the git binary cannot be found.
var ErrNoGit = errors.New("gitx: git is not installed or not on PATH")

// Branch is the branch name inside the bundles gitx writes.
const Branch = "main"

// Available reports whether the git binary can be run.
func Available() bool {
	_, err := exec.LookPath("git")
	return err == nil
}

// inheritedGitVars would redirect git away from the directory it is told to
// work in.
var inheritedGitVars = []string{
	"GIT_DIR=", "GIT_WORK_TREE=", "GIT_INDEX_FILE=", "GIT_OBJECT_DIRECTORY=",
	"GIT_ALTERNATE_OBJECT_DIRECTORIES=", "GIT_COMMON_DIR=", "GIT_NAMESPACE=",
}

type cmd struct {
	ctx   context.Context // cancels the command when set
	dir   string
	env   []string // extra variables
	stdin io.Reader
}

// git runs git in c.dir and returns its standard output.
func (c cmd) git(args ...string) (string, error) {
	// Background maintenance would outlive the command and keep writing to the repository.
	full := append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false"}, args...)
	var g *exec.Cmd
	if c.ctx != nil {
		g = exec.CommandContext(c.ctx, "git", full...)
	} else {
		g = exec.Command("git", full...)
	}
	g.Dir = c.dir
	g.Stdin = c.stdin
	g.Env = cleanEnv(c.env)
	var out, errb bytes.Buffer
	g.Stdout, g.Stderr = &out, &errb
	if err := g.Run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", ErrNoGit
		}
		return "", fmt.Errorf("gitx: git %s: %w: %s", strings.Join(args[:min(len(args), 3)], " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

func cleanEnv(extra []string) []string {
	env := []string{}
outer:
	for _, kv := range os.Environ() {
		for _, drop := range inheritedGitVars {
			if strings.HasPrefix(kv, drop[:len(drop)-1]+"=") {
				continue outer
			}
		}
		env = append(env, kv)
	}
	env = append(env, "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	return append(env, extra...)
}

func (c cmd) line(args ...string) (string, error) {
	out, err := c.git(args...)
	return strings.TrimSpace(out), err
}

// commitOf resolves ref to a commit hash in repoDir.
func commitOf(repoDir, ref string) (string, error) {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("gitx: bad ref %q", ref)
	}
	return cmd{dir: repoDir}.line("rev-parse", "--verify", "--quiet", ref+"^{commit}")
}

// scratch is a temporary bare repository that borrows the objects of a source
// repository, so commits can be built and bundled without touching it.
type scratch struct {
	dir string
	cmd
}

func newScratch(repoDir string) (*scratch, error) {
	objects, err := cmd{dir: repoDir}.line("rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "imece-git-*")
	if err != nil {
		return nil, err
	}
	s := &scratch{dir: dir, cmd: cmd{dir: dir}}
	if _, err := s.git("init", "--bare", "--quiet", "--initial-branch="+Branch, "."); err != nil {
		s.close()
		return nil, err
	}
	alt := filepath.Join(dir, "objects", "info", "alternates")
	if err := os.WriteFile(alt, []byte(filepath.ToSlash(objects)+"\n"), 0o644); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

func (s *scratch) close() { _ = os.RemoveAll(s.dir) }

// bundle writes a bundle holding the scratch repository's branch, which
// points at commit, and HEAD.
func (s *scratch) bundle(commit, out string) error {
	if _, err := s.git("update-ref", "refs/heads/"+Branch, commit); err != nil {
		return err
	}
	return s.bundleRefs(out, "HEAD", "refs/heads/"+Branch)
}

func (s *scratch) bundleRefs(out string, refs ...string) error {
	abs, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	_, err = s.git(append([]string{"bundle", "create", "--quiet", abs}, refs...)...)
	return err
}

// Full writes a bundle with the whole history of ref.
func Full(repoDir, ref, out string) error {
	commit, err := commitOf(repoDir, ref)
	if err != nil {
		return err
	}
	s, err := newScratch(repoDir)
	if err != nil {
		return err
	}
	defer s.close()
	return s.bundle(commit, out)
}

// Unpack clones a bundle into destDir, which must not exist or be empty. The
// work tree is checked out on branch main and the clone has no remote.
func Unpack(bundle, destDir string) error {
	abs, err := filepath.Abs(bundle)
	if err != nil {
		return err
	}
	if _, err := (cmd{}).git("clone", "--quiet", abs, destDir); err != nil {
		return err
	}
	_, err = cmd{dir: destDir}.git("remote", "remove", "origin")
	return err
}

// Result writes a bundle of the commits in workRepo that are on HEAD and not
// in base (a commit hash or any ref of workRepo): what the worker added.
func Result(workRepo, base, out string) error {
	baseCommit, err := commitOf(workRepo, base)
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	_, err = cmd{dir: workRepo}.git("bundle", "create", "--quiet", abs, baseCommit+"..HEAD")
	return err
}

// Fetched says where a fetched result went.
type Fetched struct {
	Ref      string // refs/heads/imece/<task>, the branch to review and merge
	Original string // refs/imece/result/<task>: the worker's commits as they came
	Replayed bool   // a snapshot's commits were rebuilt on the commit the snapshot was taken from
	Note     string // why a snapshot's commits could not be rebuilt, when they could not
}

// Fetch brings the worker's commits into refs/heads/imece/<taskID> of the
// owner's repository. The checked-out branch, the index and the work tree are
// not touched, and a branch imece/<taskID> that is checked out in any work
// tree is not moved: that is an error. inputBundle, when not empty, is the
// bundle the worker was given: its objects are fetched first into
// refs/imece/base/<taskID>, which a snapshot's result needs because the
// snapshot commit is not in the owner's history.
func Fetch(repoDir, inputBundle, resultBundle, taskID string) (Fetched, error) {
	branch := "imece/" + taskID
	ref := "refs/heads/" + branch
	base := "refs/imece/base/" + taskID
	c := cmd{dir: repoDir}
	if taskID == "" || strings.HasPrefix(taskID, "-") {
		return Fetched{}, fmt.Errorf("gitx: bad task ID %q", taskID)
	}
	if _, err := c.git("check-ref-format", ref); err != nil {
		return Fetched{}, fmt.Errorf("gitx: task ID %q is not usable in a ref name", taskID)
	}
	fetch := func(bundle, dst string) error {
		abs, err := filepath.Abs(bundle)
		if err != nil {
			return err
		}
		_, err = c.git("-c", "transfer.fsckObjects=true", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head",
			abs, "+HEAD:"+dst)
		return err
	}
	if inputBundle != "" {
		if err := fetch(inputBundle, base); err != nil {
			return Fetched{}, err
		}
	}
	raw := "refs/imece/result/" + taskID
	if err := fetch(resultBundle, raw); err != nil {
		return Fetched{}, err
	}
	tip, err := c.line("rev-parse", "--verify", raw+"^{commit}")
	if err != nil {
		return Fetched{}, err
	}
	// A snapshot's result sits on a parentless commit that is not in the
	// owner's history, so it would not merge. Replayed onto the commit the
	// snapshot was taken from, it is an ordinary branch. When that cannot be
	// done (the commit is gone, a merge commit, an old git) the branch keeps
	// the commits as they came; refs/imece/result/<task> always does.
	out := Fetched{Ref: ref, Original: raw}
	if inputBundle != "" {
		if source, ok := snapshotSource(c, base); ok {
			if replayed, err := replay(c, base, tip, source); err == nil {
				tip, out.Replayed = replayed, true
			} else {
				out.Note = "the commits could not be rebuilt on " + source + " (" + err.Error() + "): the branch keeps them " +
					"on the snapshot, so merging it needs --allow-unrelated-histories or a cherry-pick"
			}
		}
	}
	// git branch, unlike update-ref, refuses to move a branch that a work tree
	// has checked out.
	if _, err := c.git("branch", "--force", "--no-track", branch, tip); err != nil {
		return Fetched{}, err
	}
	return out, nil
}

// snapshotSource returns the commit a snapshot commit was taken from, when
// commit is a parentless snapshot whose source is in this repository.
func snapshotSource(c cmd, commit string) (string, bool) {
	out, err := c.line("log", "-1", "--format=%P%x00%an%x00%B", commit)
	if err != nil {
		return "", false
	}
	parts := strings.SplitN(out, "\x00", 3)
	if len(parts) != 3 || parts[0] != "" || parts[1] != snapshotName {
		return "", false
	}
	source, ok := strings.CutPrefix(strings.TrimSpace(parts[2]), "imece snapshot of ")
	if !ok || !isHash(source) {
		return "", false
	}
	if _, err := c.git("cat-file", "-e", source+"^{commit}"); err != nil {
		return "", false
	}
	return source, true
}

func isHash(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return false
		}
	}
	return true
}

// replay rebuilds the commits base..tip on top of onto, keeping each commit's
// author, committer, dates and message, and returns the new tip. It writes
// only objects: no ref, index or work tree changes. A merge commit or a
// conflict is an error.
func replay(c cmd, base, tip, onto string) (string, error) {
	list, err := c.line("rev-list", "--reverse", "--topo-order", "--parents", base+".."+tip)
	if err != nil {
		return "", err
	}
	if list == "" {
		return onto, nil
	}
	parent := onto
	for _, line := range strings.Split(list, "\n") {
		ids := strings.Fields(line)
		if len(ids) != 2 {
			return "", fmt.Errorf("gitx: %s is a merge or a root commit", ids[0])
		}
		commit, orig := ids[0], ids[1]
		tree, err := c.line("merge-tree", "--write-tree", "--merge-base="+orig, parent, commit)
		if err != nil {
			return "", err
		}
		tree, _, _ = strings.Cut(tree, "\n")
		meta, err := c.line("log", "-1", "--format=%an%x00%ae%x00%ad%x00%cn%x00%ce%x00%cd", "--date=raw", commit)
		if err != nil {
			return "", err
		}
		f := strings.Split(meta, "\x00")
		if len(f) != 6 {
			return "", fmt.Errorf("gitx: cannot read commit %s", commit)
		}
		msg, err := c.git("log", "-1", "--format=%B", commit)
		if err != nil {
			return "", err
		}
		mk := cmd{dir: c.dir, stdin: strings.NewReader(msg), env: []string{
			"GIT_AUTHOR_NAME=" + f[0], "GIT_AUTHOR_EMAIL=" + f[1], "GIT_AUTHOR_DATE=" + f[2],
			"GIT_COMMITTER_NAME=" + f[3], "GIT_COMMITTER_EMAIL=" + f[4], "GIT_COMMITTER_DATE=" + f[5],
		}}
		if parent, err = mk.line("-c", "commit.gpgsign=false", "commit-tree", tree, "-p", parent, "-F", "-"); err != nil {
			return "", err
		}
	}
	return parent, nil
}

// Committed is a commit Commit made.
type Committed struct {
	Commit string   // its hash
	Files  []string // the paths it changed, added or removed
	Left   []string // new files CommitTracked did not add (as .gitignore allows)
}

// ErrNothingToCommit is returned when the work tree has no change.
var ErrNothingToCommit = errors.New("gitx: nothing to commit: the work tree has no change")

// Commit records every change in the work tree of workRepo (new, changed and
// removed files, as .gitignore allows) as one commit on HEAD, by "imece
// worker". It is for a worker whose agent has no shell. Hooks, signing and
// file-system monitors are off: the repository came from another member.
func Commit(workRepo, message string) (Committed, error) {
	return commit(workRepo, message, false)
}

// CommitTracked is Commit for the changes to tracked files only: new files
// stay out of the commit, and Left names them. It is for a clone where the
// agent made its own commits: a new file it did not commit is most often one
// that a tool of the machine made (an import, a cache), not part of the work.
func CommitTracked(workRepo, message string) (Committed, error) {
	return commit(workRepo, message, true)
}

func commit(workRepo, message string, tracked bool) (Committed, error) {
	if strings.TrimSpace(message) == "" {
		return Committed{}, errors.New("gitx: a commit needs a message")
	}
	c := cmd{dir: workRepo, env: []string{
		"GIT_AUTHOR_NAME=imece worker", "GIT_AUTHOR_EMAIL=worker@imece.invalid",
		"GIT_COMMITTER_NAME=imece worker", "GIT_COMMITTER_EMAIL=worker@imece.invalid",
	}}
	safe := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-c", "commit.gpgSign=false"}
	add := "--all"
	if tracked {
		add = "--update"
	}
	if _, err := c.git(append(safe, "add", add)...); err != nil {
		return Committed{}, err
	}
	var left []string
	if tracked {
		others, err := c.git("ls-files", "--others", "--exclude-standard", "-z")
		if err != nil {
			return Committed{}, err
		}
		left = splitZ(others)
	}
	changed, err := c.git("diff", "--cached", "--name-only", "-z")
	if err != nil {
		return Committed{}, err
	}
	files := splitZ(changed)
	if changed == "" {
		return Committed{Left: left}, ErrNothingToCommit
	}
	// The message goes on stdin, so no text of it is read as an option.
	withMsg := c
	withMsg.stdin = strings.NewReader(message)
	if _, err := withMsg.git(append(safe, "commit", "--quiet", "--no-verify", "--file", "-")...); err != nil {
		return Committed{}, err
	}
	head, err := c.line("rev-parse", "HEAD")
	return Committed{Commit: head, Files: files, Left: left}, err
}

// splitZ splits the NUL-separated output of git; empty output is no path.
func splitZ(out string) []string {
	if out = strings.TrimRight(out, "\x00"); out == "" {
		return nil
	}
	return strings.Split(out, "\x00")
}
