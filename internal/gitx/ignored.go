package gitx

import (
	"errors"
	"os/exec"
	"strings"
)

// Ignored lists the paths of repoDir's work tree that git ignores: build
// output, caches, downloaded packages. A folder that holds only ignored files
// is one entry and ends in "/". Each path is ignored in both repoDir and in
// also (another clone of the same repository), so that it can move from one
// to the other and stay out of the commits there.
func Ignored(repoDir, also string) ([]string, error) {
	out, err := cmd{dir: repoDir}.git("ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		return nil, err
	}
	paths := splitZ(out)
	for _, dir := range []string{repoDir, also} {
		if len(paths) == 0 {
			break
		}
		if paths, err = checkIgnore(dir, paths); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

// checkIgnore returns those of paths that git ignores in repoDir. A path that
// ends in "/" is taken as a folder, which need not be there.
func checkIgnore(repoDir string, paths []string) ([]string, error) {
	c := cmd{dir: repoDir, stdin: strings.NewReader(strings.Join(paths, "\x00") + "\x00")}
	out, err := c.git("check-ignore", "-z", "--stdin")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil, nil // none is ignored
	}
	if err != nil {
		return nil, err
	}
	return splitZ(out), nil
}
