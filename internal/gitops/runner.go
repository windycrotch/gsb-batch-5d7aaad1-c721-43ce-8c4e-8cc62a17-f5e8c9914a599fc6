// Package gitops wraps the git command line. Every call uses an argument
// vector, a minimal environment and a timeout. Nothing here runs a shell.
package gitops

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Credential is one host's git username and token. An empty username means
// the token is sent as the username, which is how Gitea and Forgejo expect it.
type Credential struct {
	Username string `json:"username"`
	Token    string `json:"token"`
}

var branchPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

// ErrBranchMissing reports a named branch that the remote does not have. It is
// distinct from a network failure so callers can report the right status.
var ErrBranchMissing = errors.New("branch does not exist on the remote")

// Runner executes git for one application. It is safe for concurrent use
// because it holds no mutable per-command state.
type Runner struct {
	gitPath          string
	timeout          time.Duration
	credentials      map[string]Credential
	allowedProtocols string
	askPass          string
}

// New creates a git runner. allowedProtocols is passed to GIT_ALLOW_PROTOCOL;
// production uses "https" and tests add "file" so local fixtures work.
func New(gitPath string, timeout time.Duration, credentials map[string]Credential, allowedProtocols string) *Runner {
	if strings.TrimSpace(gitPath) == "" {
		gitPath = "git"
	}
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}

	runner := &Runner{
		gitPath:          gitPath,
		timeout:          timeout,
		credentials:      credentials,
		allowedProtocols: allowedProtocols,
	}
	if len(credentials) > 0 {
		if executable, err := os.Executable(); err == nil {
			runner.askPass = executable
		}
	}
	return runner
}

// DefaultBranch asks the remote which branch HEAD points at.
func (r *Runner) DefaultBranch(ctx context.Context, url string) (string, error) {
	output, err := r.run(ctx, "ls-remote", "--symref", "--", url, "HEAD")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "ref:" {
			continue
		}
		branch := strings.TrimPrefix(fields[1], "refs/heads/")
		if !validBranch(branch) {
			return "", fmt.Errorf("remote returned an invalid default branch")
		}
		return branch, nil
	}
	return "", fmt.Errorf("could not determine the default branch")
}

// BranchList is the remote's default branch and its branch names.
type BranchList struct {
	Default string
	Names   []string
}

// ListBranches returns the branch names advertised by the remote. Pull refs
// and tags are ignored.
func (r *Runner) ListBranches(ctx context.Context, url string) (BranchList, error) {
	output, err := r.run(ctx, "ls-remote", "--symref", "--", url)
	if err != nil {
		return BranchList{}, err
	}

	var list BranchList
	seen := make(map[string]bool)
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if fields[0] == "ref:" {
			if branch := strings.TrimPrefix(fields[1], "refs/heads/"); branch != fields[1] && validBranch(branch) {
				list.Default = branch
			}
			continue
		}
		if !strings.HasPrefix(fields[1], "refs/heads/") {
			continue
		}
		branch := strings.TrimPrefix(fields[1], "refs/heads/")
		if !validBranch(branch) || seen[branch] {
			continue
		}
		seen[branch] = true
		list.Names = append(list.Names, branch)
	}
	sort.Strings(list.Names)
	return list, nil
}

// RemoteHead returns the commit at refs/heads/<branch> on the remote.
func (r *Runner) RemoteHead(ctx context.Context, url, branch string) (string, error) {
	if !validBranch(branch) {
		return "", fmt.Errorf("invalid branch name")
	}
	output, err := r.run(ctx, "ls-remote", "--heads", "--", url, "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(output)
	if len(fields) == 0 {
		return "", fmt.Errorf("branch %q: %w", branch, ErrBranchMissing)
	}
	return fields[0], nil
}

// Clone creates a full-history checkout of one branch. It clones into a
// temporary directory beside the destination and renames it into place only
// after the clone succeeds, so a failed clone cannot leave a half repository.
func (r *Runner) Clone(ctx context.Context, url, branch, dest string) (string, error) {
	if !validBranch(branch) {
		return "", fmt.Errorf("invalid branch name")
	}
	if dest == "" {
		return "", fmt.Errorf("destination is empty")
	}

	parent := filepath.Dir(dest)
	if err := ensureDirectory(parent); err != nil {
		return "", err
	}
	if _, err := os.Lstat(dest); err == nil {
		return "", fmt.Errorf("destination already exists: %s", dest)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("inspect destination: %w", err)
	}

	suffix, err := randomSuffix()
	if err != nil {
		return "", err
	}
	temporary := dest + ".partial-" + suffix
	defer func() {
		// A successful rename makes this a no-op. On every error path the
		// partial clone is removed so the destination stays clean.
		_ = os.RemoveAll(temporary)
	}()

	if _, err := r.run(ctx, "clone", "--branch", branch, "--single-branch", "--no-recurse-submodules", "--", url, temporary); err != nil {
		return "", err
	}

	head, err := r.Head(ctx, temporary)
	if err != nil {
		return "", err
	}
	if err := os.Rename(temporary, dest); err != nil {
		return "", fmt.Errorf("move clone into place: %w", err)
	}
	return head, nil
}

// Head returns the current commit of a working tree.
func (r *Runner) Head(ctx context.Context, path string) (string, error) {
	head, _, err := r.HeadInfo(ctx, path)
	return head, err
}

// HeadInfo returns the current commit and its author timestamp. The author date
// is the time the commit was made; the committer date can differ after a
// rebase or cherry-pick.
func (r *Runner) HeadInfo(ctx context.Context, path string) (string, time.Time, error) {
	output, err := r.run(ctx, "-C", path, "show", "-s", "--format=%H%x00%aI", "HEAD")
	if err != nil {
		return "", time.Time{}, err
	}
	parts := strings.SplitN(strings.TrimSpace(output), "\x00", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", time.Time{}, fmt.Errorf("git returned an unexpected commit format")
	}
	committedAt, err := time.Parse(time.RFC3339, parts[1])
	if err != nil {
		return "", time.Time{}, fmt.Errorf("parse commit timestamp: %w", err)
	}
	return parts[0], committedAt, nil
}

// CurrentBranch returns the checked-out branch, or an error for a detached
// working tree.
func (r *Runner) CurrentBranch(ctx context.Context, path string) (string, error) {
	output, err := r.run(ctx, "-C", path, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(output), nil
}

// IsClean reports whether the working tree has no tracked or untracked changes.
func (r *Runner) IsClean(ctx context.Context, path string) (bool, error) {
	output, err := r.run(ctx, "-C", path, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(output) == "", nil
}

// Fetch updates the remote-tracking refs without touching the working tree.
func (r *Runner) Fetch(ctx context.Context, path string) error {
	_, err := r.run(ctx, "-C", path, "fetch", "--prune", "origin")
	return err
}

// FastForward merges origin/<branch> only when it can do so without a merge
// commit. A dirty tree or a diverged history returns an error.
func (r *Runner) FastForward(ctx context.Context, path, branch string) error {
	if !validBranch(branch) {
		return fmt.Errorf("invalid branch name")
	}
	current, err := r.CurrentBranch(ctx, path)
	if err != nil {
		return fmt.Errorf("read current branch: %w", err)
	}
	if current != branch {
		return fmt.Errorf("working tree is on %q, expected %q", current, branch)
	}
	_, err = r.run(ctx, "-C", path, "merge", "--ff-only", "origin/"+branch)
	return err
}

// ArchiveZip streams the tracked files at HEAD as a ZIP archive. It uses Git's
// archive support so the .git directory, untracked files and local changes are
// not included.
func (r *Runner) ArchiveZip(ctx context.Context, path string, output io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if r.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.timeout)
		defer cancel()
	}

	command := exec.CommandContext(ctx, r.gitPath, "-C", path, "archive", "--format=zip", "HEAD")
	command.Env = r.environment()
	command.Stdout = output

	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			return fmt.Errorf("git archive failed: %w", err)
		}
		return fmt.Errorf("git archive failed: %w: %s", err, detail)
	}
	return nil
}

// IsWorkTree reports whether path is a git working tree.
func (r *Runner) IsWorkTree(path string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	defer cancel()
	output, err := r.run(ctx, "-C", path, "rev-parse", "--is-inside-work-tree")
	return err == nil && strings.TrimSpace(output) == "true"
}

func (r *Runner) run(ctx context.Context, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.timeout)
		defer cancel()
	}

	command := exec.CommandContext(ctx, r.gitPath, args...)
	command.Env = r.environment()

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr

	err := command.Run()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if len(detail) > 1000 {
			detail = detail[:1000] + "..."
		}
		if detail == "" {
			return "", fmt.Errorf("git %s failed: %w", args[0], err)
		}
		return "", fmt.Errorf("git %s failed: %w: %s", args[0], err, detail)
	}
	return stdout.String(), nil
}

func (r *Runner) environment() []string {
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/local/bin:/usr/bin:/bin"
	}
	home := os.Getenv("HOME")
	if home == "" {
		home = os.TempDir()
	}
	temp := os.Getenv("TMPDIR")
	if temp == "" {
		temp = os.TempDir()
	}

	env := []string{
		"PATH=" + path,
		"HOME=" + home,
		"TMPDIR=" + temp,
		"LC_ALL=C",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_LFS_SKIP_SMUDGE=1",
	}
	if r.allowedProtocols != "" {
		env = append(env, "GIT_ALLOW_PROTOCOL="+r.allowedProtocols)
	}
	if len(r.credentials) > 0 && r.askPass != "" {
		if encoded, err := json.Marshal(r.credentials); err == nil {
			env = append(env, "REPOHERDER_CREDENTIALS="+string(encoded))
			env = append(env, "REPOHERDER_ASKPASS=1", "GIT_ASKPASS="+r.askPass)
		}
	}
	return env
}

func ensureDirectory(path string) error {
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("destination parent is a symlink: %s", path)
		}
		if !info.IsDir() {
			return fmt.Errorf("destination parent is not a directory: %s", path)
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("inspect destination parent: %w", err)
	}
	if err := os.MkdirAll(path, 0755); err != nil {
		return fmt.Errorf("create destination parent: %w", err)
	}
	return nil
}

func randomSuffix() (string, error) {
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("create temporary name: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// ValidBranch reports whether a branch name is safe to pass to git.
func ValidBranch(branch string) bool {
	return validBranch(branch)
}

func validBranch(branch string) bool {
	if branch == "" || len(branch) > 255 {
		return false
	}
	if strings.Contains(branch, "..") || strings.Contains(branch, "//") || strings.HasSuffix(branch, "/") {
		return false
	}
	if strings.HasSuffix(branch, ".lock") {
		return false
	}
	return branchPattern.MatchString(branch)
}
