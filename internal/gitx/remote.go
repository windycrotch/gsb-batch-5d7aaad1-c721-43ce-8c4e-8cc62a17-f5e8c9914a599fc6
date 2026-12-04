package gitx

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// RemoteProtocols are the transports a remote repository may use. A local
// path or file:// would read the worker's own repositories and ext:: runs a
// command, so neither is allowed; tests add "file" for a local remote.
var RemoteProtocols = []string{"https", "ssh"}

// scpLike is git's [user@]host:path form of an ssh URL. A one-letter host
// would be a Windows drive.
var scpLike = regexp.MustCompile(`^(?:[A-Za-z0-9._-]+@)?[A-Za-z0-9.-]{2,}:\S+$`)

// CheckRemote reports whether rawURL may name a remote repository: one of
// RemoteProtocols, with no password in it (a card is read by every member).
func CheckRemote(rawURL string) error {
	if rawURL == "" || strings.HasPrefix(rawURL, "-") || strings.ContainsAny(rawURL, " \t\r\n\x00") {
		return fmt.Errorf("gitx: bad repository URL %q", rawURL)
	}
	allowed := func(p string) bool {
		for _, x := range RemoteProtocols {
			if x == p {
				return true
			}
		}
		return false
	}
	if strings.Contains(rawURL, "::") {
		return fmt.Errorf("gitx: the repository URL %q uses a remote helper; use one of %s", rawURL, strings.Join(RemoteProtocols, ", "))
	}
	if u, err := url.Parse(rawURL); err == nil && u.Scheme != "" && strings.Contains(rawURL, "://") {
		scheme := strings.ToLower(u.Scheme)
		if scheme == "git+ssh" || scheme == "ssh+git" {
			scheme = "ssh"
		}
		if !allowed(scheme) {
			return fmt.Errorf("gitx: the repository URL %q uses %s; use one of %s", rawURL, scheme, strings.Join(RemoteProtocols, ", "))
		}
		if _, has := u.User.Password(); has {
			return errors.New("gitx: the repository URL holds a password; members read the task, so give the URL without it")
		}
		if scheme != "file" && u.Host == "" {
			return fmt.Errorf("gitx: the repository URL %q names no host", rawURL)
		}
		return nil
	}
	if scpLike.MatchString(rawURL) && allowed("ssh") {
		return nil
	}
	return fmt.Errorf("gitx: %q is not a repository URL (use https://… or ssh://…)", rawURL)
}

// remoteCmd runs git against a remote another member named: only the allowed
// transports, no hooks, no prompt (ssh in batch mode unless the user chose
// an ssh command), and cancelled with ctx. The user's own git configuration,
// credentials and keys are used.
func remoteCmd(ctx context.Context, dir string) cmd {
	env := []string{"GIT_PROTOCOL_FROM_USER=0"}
	if os.Getenv("GIT_SSH_COMMAND") == "" && os.Getenv("GIT_SSH") == "" {
		if v, _ := (cmd{}).line("config", "--get", "core.sshCommand"); v == "" {
			env = append(env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
		}
	}
	return cmd{dir: dir, env: env, ctx: ctx}
}

func remoteArgs(args ...string) []string {
	pre := []string{"-c", "protocol.allow=never", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false",
		"-c", "submodule.recurse=false", "-c", "fetch.recurseSubmodules=false"}
	for _, p := range RemoteProtocols {
		pre = append(pre, "-c", "protocol."+p+".allow=always")
	}
	return append(pre, args...)
}

// ResolveRemote returns the commit ref names in the remote repository (a
// full hash is returned as it is), and the branch of the remote that ref
// names: ref itself when it is a branch, the branch HEAD points at for "" or
// HEAD, else "".
func ResolveRemote(ctx context.Context, rawURL, ref string) (commit, branch string, err error) {
	if err := CheckRemote(rawURL); err != nil {
		return "", "", err
	}
	if isHash(ref) {
		return ref, "", nil
	}
	if ref == "" {
		ref = "HEAD"
	}
	if strings.HasPrefix(ref, "-") {
		return "", "", fmt.Errorf("gitx: bad ref %q", ref)
	}
	out, err := remoteCmd(ctx, "").line(remoteArgs("ls-remote", "--symref", "--", rawURL, ref, ref+"^{}")...)
	if err != nil {
		return "", "", err
	}
	// An annotated tag is listed twice: the tag, then the commit (^{}). A
	// symbolic ref (HEAD) comes as "ref: refs/heads/<branch>\tHEAD".
	found := map[string]string{}
	symref := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		oid, name, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		if target, isRef := strings.CutPrefix(oid, "ref: "); isRef {
			symref[name] = target
		} else if isHash(oid) {
			found[name] = oid
		}
	}
	branchOf := func(name string) string {
		if t, ok := symref[name]; ok {
			name = t
		}
		b, _ := strings.CutPrefix(name, "refs/heads/")
		if b == name || CheckBranch(b) != nil {
			return ""
		}
		return b
	}
	for _, name := range []string{ref, "refs/heads/" + ref, "refs/tags/" + ref + "^{}", "refs/tags/" + ref, ref + "^{}"} {
		if oid, ok := found[name+"^{}"]; ok && !strings.HasSuffix(name, "^{}") {
			return oid, branchOf(name), nil
		}
		if oid, ok := found[name]; ok {
			return oid, branchOf(name), nil
		}
	}
	return "", "", fmt.Errorf("gitx: %s has no ref %q", rawURL, ref)
}

// branchRE is the form of a branch name that a task may carry: git's rules
// for a ref name, kept to plain characters, so that the name is safe to read
// from another member's text and to pass to git.
var branchRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/-]*$`)

// BaseRef is the ref of a clone of CloneRemote that names the commit it
// started from.
const BaseRef = "refs/imece/base"

// BranchHead is the ref CloneRemote starts from for the head of branch: the
// remote's default branch (HEAD) when branch is empty.
func BranchHead(branch string) string {
	if branch == "" {
		return "HEAD"
	}
	return "refs/heads/" + branch
}

// CheckBranch reports whether name may name a branch of a remote repository
// in a task.
func CheckBranch(name string) error {
	bad := !branchRE.MatchString(name) || len(name) > 200 || strings.Contains(name, "..") ||
		strings.Contains(name, "//") || strings.Contains(name, "/.") || strings.HasSuffix(name, "/") ||
		strings.HasSuffix(name, ".") || strings.HasSuffix(name, ".lock") || strings.Contains(name, ".lock/") || name == "HEAD"
	if bad {
		return fmt.Errorf("gitx: %q is not a usable branch name", name)
	}
	return nil
}

// UpstreamBranch is the branch of the remote at rawURL that ref (default
// HEAD) of repoDir comes from: the upstream of a local branch, or the branch
// of a remote-tracking ref. It is "" when ref is no such branch, or its remote
// has another URL.
func UpstreamBranch(repoDir, ref, rawURL string) string {
	c := cmd{dir: repoDir}
	if ref == "" || ref == "HEAD" {
		b, err := c.line("symbolic-ref", "--quiet", "HEAD")
		if err != nil {
			return ""
		}
		ref = b
	} else if strings.HasPrefix(ref, "-") {
		return ""
	} else if full, err := c.line("rev-parse", "--symbolic-full-name", ref); err == nil && full != "" {
		ref = full
	}
	var remote, branch string
	if local, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		remote, _ = c.line("config", "--get", "branch."+local+".remote")
		merge, _ := c.line("config", "--get", "branch."+local+".merge")
		branch, _ = strings.CutPrefix(merge, "refs/heads/")
	} else if rest, ok := strings.CutPrefix(ref, "refs/remotes/"); ok {
		remote, branch, _ = strings.Cut(rest, "/")
	}
	if remote == "" || branch == "" || CheckBranch(branch) != nil {
		return ""
	}
	if u, _ := c.line("config", "--get", "remote."+remote+".url"); u != rawURL {
		return ""
	}
	return branch
}

// CloneRemote fetches commit from the remote repository into destDir, which
// must not exist, with the work tree checked out on branch main. shallow
// fetches the commit without its history. A clone that fails or is
// cancelled leaves nothing at destDir.
//
// The clone gets the remote as origin, so that the worker can pull and push
// with plain git: its configuration allows only RemoteProtocols, runs no
// hooks and no submodules, and, with push, makes that branch of origin the
// upstream of main for git pull and git push.
//
// commit is a full hash, or a ref that BranchHead gives: then the clone starts
// from the commit that ref names in the remote now. Either way the commit it
// starts from stays in the clone as BaseRef.
func CloneRemote(ctx context.Context, rawURL, commit string, shallow bool, destDir, push string) error {
	if err := CheckRemote(rawURL); err != nil {
		return err
	}
	if push != "" {
		if err := CheckBranch(push); err != nil {
			return err
		}
	}
	pinned := isHash(commit)
	if b, ok := strings.CutPrefix(commit, "refs/heads/"); !pinned && commit != "HEAD" && (!ok || CheckBranch(b) != nil) {
		return fmt.Errorf("gitx: bad commit %q", commit)
	}
	tmp, err := os.MkdirTemp(filepath.Dir(destDir), ".clone-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	local := cmd{dir: tmp}
	if _, err := local.git("init", "--quiet", "--initial-branch="+Branch, "."); err != nil {
		return err
	}
	fetch := []string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head"}
	if shallow {
		fetch = append(fetch, "--depth=1")
	}
	fetch = append(fetch, "--", rawURL, "+"+commit+":"+BaseRef)
	if _, err := remoteCmd(ctx, tmp).git(remoteArgs(fetch...)...); err != nil {
		return err
	}
	if !pinned {
		if commit, err = commitOf(tmp, BaseRef); err != nil {
			return err
		}
	}
	if _, err := local.git(remoteArgs("checkout", "--quiet", "-B", Branch, commit)...); err != nil {
		return err
	}
	if head, err := local.line("rev-parse", "HEAD"); err != nil || head != commit {
		return fmt.Errorf("gitx: the clone is at %q, not %s", head, commit)
	}
	if err := setOrigin(local, rawURL, push); err != nil {
		return err
	}
	return os.Rename(tmp, destDir)
}

// setOrigin writes the remote and the safety settings of a clone into its
// configuration, which the worker's own git then reads.
func setOrigin(c cmd, rawURL, push string) error {
	conf := [][2]string{
		{"remote.origin.url", rawURL},
		{"remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"},
		{"remote.origin.tagOpt", "--no-tags"},
		{"core.hooksPath", os.DevNull},
		{"core.fsmonitor", "false"},
		{"submodule.recurse", "false"},
		{"fetch.recurseSubmodules", "false"},
		{"protocol.allow", "never"},
		{"pull.rebase", "false"},
	}
	for _, p := range RemoteProtocols {
		conf = append(conf, [2]string{"protocol." + p + ".allow", "always"})
	}
	if push != "" {
		conf = append(conf,
			[2]string{"branch." + Branch + ".remote", "origin"},
			[2]string{"branch." + Branch + ".merge", "refs/heads/" + push},
			[2]string{"remote.origin.push", "refs/heads/" + Branch + ":refs/heads/" + push},
			[2]string{"push.default", "upstream"})
	}
	for _, kv := range conf {
		if _, err := c.git("config", "--local", kv[0], kv[1]); err != nil {
			return err
		}
	}
	return nil
}

// FetchRemoteCommit makes sure commit is in the repository at repoDir,
// fetching it from the remote under refs/imece/base/<taskID> if it is not.
func FetchRemoteCommit(ctx context.Context, repoDir, rawURL, commit, taskID string) error {
	if _, err := commitOf(repoDir, commit); err == nil {
		return nil
	}
	if err := CheckRemote(rawURL); err != nil {
		return err
	}
	ref := "refs/imece/base/" + taskID
	if _, err := (cmd{dir: repoDir}).git("check-ref-format", ref); err != nil {
		return fmt.Errorf("gitx: task ID %q is not usable in a ref name", taskID)
	}
	_, err := remoteCmd(ctx, repoDir).git(remoteArgs("fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--", rawURL, "+"+commit+":"+ref)...)
	return err
}

// OnRemote reports whether commit is on a remote-tracking branch of repoDir,
// that is, whether a worker can fetch it from the remote.
func OnRemote(repoDir, commit string) bool {
	out, err := (cmd{dir: repoDir}).line("branch", "--remotes", "--contains", commit)
	return err == nil && out != ""
}

// RemoteURL is the URL of the repository's remote: origin, or the only one.
func RemoteURL(repoDir string) (string, error) {
	c := cmd{dir: repoDir}
	if u, err := c.line("config", "--get", "remote.origin.url"); err == nil && u != "" {
		return u, nil
	}
	names, _ := c.line("remote")
	if list := strings.Fields(names); len(list) == 1 {
		return c.line("config", "--get", "remote."+list[0]+".url")
	}
	return "", errors.New("gitx: the repository has no origin remote: pass the URL")
}

// Head resolves ref (default HEAD) to a commit hash in repoDir.
func Head(repoDir, ref string) (string, error) {
	if ref == "" {
		ref = "HEAD"
	}
	return commitOf(repoDir, ref)
}
