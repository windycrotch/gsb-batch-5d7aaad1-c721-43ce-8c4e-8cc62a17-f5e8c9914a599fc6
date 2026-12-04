package blob

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"imece/internal/proto"
)

// Limits on the names of files a task carries.
const (
	MaxNameLen    = 240
	MaxSegmentLen = 100
	MaxFiles      = 1000
)

// ErrBadName is returned for a file name that is not safe to create on every
// platform.
var ErrBadName = errors.New("blob: unsafe file name")

var reserved = map[string]bool{"con": true, "prn": true, "aux": true, "nul": true}

func isReservedDevice(segment string) bool {
	stem := segment
	if i := strings.IndexByte(stem, '.'); i >= 0 {
		stem = stem[:i]
	}
	stem = strings.ToLower(strings.TrimRight(stem, " "))
	if reserved[stem] {
		return true
	}
	return len(stem) == 4 && (strings.HasPrefix(stem, "com") || strings.HasPrefix(stem, "lpt")) &&
		stem[3] >= '1' && stem[3] <= '9'
}

// ValidName checks the name of a file in a task: a relative path with forward
// slashes whose segments are valid on Windows, macOS and Linux alike.
func ValidName(name string) error {
	bad := func(why string) error { return fmt.Errorf("%w %q: %s", ErrBadName, name, why) }
	if name == "" || len(name) > MaxNameLen {
		return bad("empty or too long")
	}
	if !utf8.ValidString(name) {
		return bad("not valid UTF-8")
	}
	for _, r := range name {
		switch {
		case r < 0x20 || r == 0x7f:
			return bad("control character")
		case r == '\\' || r == ':':
			return bad("backslash or colon")
		case strings.ContainsRune(`<>"|?*`, r):
			return bad("character not allowed on Windows")
		}
	}
	for _, seg := range strings.Split(name, "/") {
		switch {
		case seg == "" || seg == "." || seg == "..":
			return bad("empty, . or .. segment")
		case len(seg) > MaxSegmentLen:
			return bad("segment too long")
		case strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " "):
			return bad("segment ends in a dot or space")
		case isReservedDevice(seg):
			return bad("reserved device name")
		}
	}
	return nil
}

// ValidNames checks every name and refuses two that differ only by letter
// case (they would collide on a case-insensitive file system), and the same
// name twice.
func ValidNames(refs []proto.BlobRef) error {
	if len(refs) > MaxFiles {
		return fmt.Errorf("%w: more than %d files", ErrBadName, MaxFiles)
	}
	seen := make(map[string]string, len(refs))
	for _, r := range refs {
		if err := ValidName(r.Name); err != nil {
			return err
		}
		key := strings.ToLower(r.Name)
		if prev, dup := seen[key]; dup {
			return fmt.Errorf("%w: %q and %q collide", ErrBadName, prev, r.Name)
		}
		seen[key] = r.Name
	}
	// A file may not also be a directory holding another file.
	for key, name := range seen {
		for i := strings.IndexByte(key, '/'); i >= 0; {
			if other, clash := seen[key[:i]]; clash {
				return fmt.Errorf("%w: %q is both a file and a directory (%q)", ErrBadName, other, name)
			}
			j := strings.IndexByte(key[i+1:], '/')
			if j < 0 {
				break
			}
			i += 1 + j
		}
	}
	return nil
}
