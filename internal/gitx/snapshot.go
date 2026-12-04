package gitx

import (
	"fmt"
	"strings"
)

// Fixed identity and date of a snapshot commit, so the same input always
// gives the same commit hash.
const (
	snapshotName  = "imece"
	snapshotEmail = "imece@localhost"
	snapshotDate  = "946684800 +0000" // 2000-01-01T00:00:00Z
)

// Snapshot writes a bundle holding one parentless commit whose tree is the
// tree of ref, restricted to paths when any are given (files and directories,
// relative to the repository root). It returns the snapshot commit's hash,
// which is what a worker's Result is based on. The repository the snapshot
// is taken from is not changed: no refs, index or work tree.
func Snapshot(repoDir, ref string, paths []string, out string) (string, error) {
	source, err := commitOf(repoDir, ref)
	if err != nil {
		return "", err
	}
	s, err := newScratch(repoDir)
	if err != nil {
		return "", err
	}
	defer s.close()
	tree, err := s.treeOf(source, paths)
	if err != nil {
		return "", err
	}
	s.env = []string{
		"GIT_AUTHOR_NAME=" + snapshotName, "GIT_AUTHOR_EMAIL=" + snapshotEmail, "GIT_AUTHOR_DATE=" + snapshotDate,
		"GIT_COMMITTER_NAME=" + snapshotName, "GIT_COMMITTER_EMAIL=" + snapshotEmail, "GIT_COMMITTER_DATE=" + snapshotDate,
	}
	commit, err := s.line("-c", "commit.gpgsign=false", "commit-tree", tree, "-m", "imece snapshot of "+source)
	if err != nil {
		return "", err
	}
	return commit, s.bundle(commit, out)
}

// treeOf returns the tree of a commit, limited to paths when given.
func (s *scratch) treeOf(commit string, paths []string) (string, error) {
	if len(paths) == 0 {
		return s.line("rev-parse", "--verify", commit+"^{tree}")
	}
	for _, p := range paths {
		if p == "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, ":") || strings.Contains(p, "\x00") {
			return "", fmt.Errorf("gitx: bad path %q", p)
		}
	}
	entries, err := s.git(append([]string{"ls-tree", "-r", "-z", commit, "--"}, paths...)...)
	if err != nil {
		return "", err
	}
	if entries == "" {
		return "", fmt.Errorf("gitx: none of the paths %q exists in %s", paths, commit)
	}
	idx := cmd{dir: s.dir, env: []string{"GIT_INDEX_FILE=" + s.dir + "/imece-index"}, stdin: strings.NewReader(entries)}
	if _, err := idx.git("update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	return cmd{dir: s.dir, env: idx.env}.line("write-tree")
}
