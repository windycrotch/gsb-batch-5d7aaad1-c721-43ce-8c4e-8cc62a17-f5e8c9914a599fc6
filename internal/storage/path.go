// Package storage contains the path rules for local checkouts. Keeping these
// rules in one place makes it harder for a URL or a state file to point a
// clone outside a directory the operator mounted.
package storage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

var componentPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// SafeJoin builds the checkout path for a repository and verifies that it stays
// below root. Existing symlink components are rejected so a link cannot move
// the clone somewhere else.
func SafeJoin(root, owner, name string) (string, error) {
	return SafeJoinCategory(root, "", owner, name)
}

// SafeJoinCategory is SafeJoin with an optional category directory. An empty
// category keeps the original <root>/<owner>/<repo> layout.
func SafeJoinCategory(root, category, owner, name string) (string, error) {
	return SafeJoinLayout(root, category, "", owner, name, false, false)
}

// SafeJoinLayout builds the path for the requested layout without a custom
// subdirectory. Flat omits the owner directory. IncludeHost adds the host
// below the category, which keeps repositories with the same namespace on
// different hosts apart.
func SafeJoinLayout(root, category, host, owner, name string, flat, includeHost bool) (string, error) {
	return SafeJoinLayoutSubdir(root, category, "", host, owner, name, flat, includeHost)
}

// SafeJoinLayoutSubdir builds the path for the requested layout. The optional
// custom subdirectory sits inside the category, so the result is
// <root>/<category>/<subdir>/<host>/<owner>/<name>. Flat omits the owner
// directory and IncludeHost adds the host folder above the owner.
func SafeJoinLayoutSubdir(root, category, subdir, host, owner, name string, flat, includeHost bool) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", fmt.Errorf("storage root is empty")
	}
	if !validComponent(name) {
		return "", fmt.Errorf("invalid repository name")
	}
	category = strings.TrimSpace(category)
	if category != "" && !validCategory(category) {
		return "", fmt.Errorf("invalid category %q", category)
	}
	subdirParts, err := subdirParts(subdir)
	if err != nil {
		return "", err
	}

	parts := []string{}
	if category != "" {
		parts = append(parts, category)
	}
	parts = append(parts, subdirParts...)
	if includeHost {
		hostPart, err := hostComponent(host)
		if err != nil {
			return "", err
		}
		parts = append(parts, hostPart)
	}
	if !flat {
		for _, segment := range strings.Split(owner, "/") {
			if !validComponent(segment) {
				return "", fmt.Errorf("invalid repository owner or group")
			}
			parts = append(parts, segment)
		}
	}
	parts = append(parts, name)
	return safeJoin(root, parts...)
}

// hostComponent turns a hostname, optionally with a port, into one safe
// directory name. GitLab on :8443 becomes gitlab.example.com_8443.
func hostComponent(host string) (string, error) {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return "", fmt.Errorf("repository host is empty")
	}
	host = strings.ReplaceAll(host, ":", "_")
	if !validComponent(host) || strings.Contains(host, "..") {
		return "", fmt.Errorf("invalid repository host %q", host)
	}
	return host, nil
}

// subdirParts validates a custom subdirectory and returns its components.
func subdirParts(subdir string) ([]string, error) {
	subdir = strings.TrimSpace(subdir)
	if subdir == "" {
		return nil, nil
	}
	if strings.HasPrefix(subdir, "/") || strings.HasPrefix(subdir, `\`) {
		return nil, fmt.Errorf("custom directory must be relative")
	}

	parts := strings.Split(strings.ReplaceAll(subdir, `\`, "/"), "/")
	if len(parts) > 8 {
		return nil, fmt.Errorf("custom directory is too deep")
	}
	for _, part := range parts {
		if !validCategory(part) {
			return nil, fmt.Errorf("invalid directory component %q", part)
		}
	}
	return parts, nil
}

// SafeSubdir returns a directory below root without applying a category. An
// empty subdir returns the root itself.
func SafeSubdir(root, subdir string) (string, error) {
	parts, err := subdirParts(subdir)
	if err != nil {
		return "", err
	}
	return safeJoin(root, parts...)
}

func safeJoin(root string, parts ...string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", fmt.Errorf("storage root is empty")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve storage root: %w", err)
	}
	root = filepath.Clean(root)

	all := append([]string{root}, parts...)
	destination := filepath.Join(all...)

	relative, err := filepath.Rel(root, destination)
	if err != nil {
		return "", fmt.Errorf("check destination: %w", err)
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("destination escapes the storage root")
	}

	// The destination may not exist yet, so walk only the components that do.
	// A symlink anywhere between the root and the destination is a red flag.
	current := root
	if info, statErr := os.Lstat(current); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("storage root is a symlink")
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return "", fmt.Errorf("inspect storage root: %w", statErr)
	}

	for _, part := range strings.Split(relative, string(os.PathSeparator)) {
		current = filepath.Join(current, part)
		info, statErr := os.Lstat(current)
		if errors.Is(statErr, fs.ErrNotExist) {
			break
		}
		if statErr != nil {
			return "", fmt.Errorf("inspect destination: %w", statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("destination contains a symlink: %s", current)
		}
	}

	return destination, nil
}

// CheckDestination rejects anything already present at path. RepoHerder never
// adopts or overwrites an existing directory.
func CheckDestination(path string) error {
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("destination is a symlink: %s", path)
		}
		return fmt.Errorf("destination already exists: %s", path)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("inspect destination: %w", err)
}

func validComponent(value string) bool {
	return value != "." && value != ".." && len(value) <= 100 && componentPattern.MatchString(value)
}

// validCategory is looser than validComponent so names such as "Home Lab" are
// allowed, but it still guarantees a single safe path component.
func validCategory(value string) bool {
	if value == "" || len(value) > 64 {
		return false
	}
	if value == "." || value == ".." || strings.HasPrefix(value, ".") {
		return false
	}
	if strings.ContainsAny(value, `/\<>:"|?*`) {
		return false
	}
	for _, char := range value {
		if char == 0 || unicode.IsControl(char) {
			return false
		}
	}
	return true
}
