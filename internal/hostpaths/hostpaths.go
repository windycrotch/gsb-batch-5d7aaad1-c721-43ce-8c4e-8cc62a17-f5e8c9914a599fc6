// Package hostpaths picks host directories that were renamed with runbox
// 1.0.0 (rfc RBX-001): a host upgraded from 0.2x keeps using its old
// directories (they hold live state: runner disk images, the runner
// network's host runners, the registry cache) until it is migrated; a fresh
// host gets the new names.
package hostpaths

import (
	"os"
	"path/filepath"
)

// FS answers "does this directory exist"; Root prefixes every path (tests).
type FS struct{ Root string }

// Host is the real file system.
var Host = FS{}

func (f FS) exists(p string) bool {
	st, err := os.Stat(filepath.Join(f.Root, p))
	return err == nil && st.IsDir()
}

// Pick: env (systemd's StateDirectory/RuntimeDirectory) if set, else cur,
// except when only legacy exists.
func (f FS) Pick(env, cur, legacy string) string {
	if env != "" {
		return env
	}
	got, _ := f.LegacyDefault(cur, legacy)
	return got
}

// LegacyDefault: legacy (and true) when it exists and cur doesn't, else cur.
// For option defaults only: an explicitly set value is never replaced.
func (f FS) LegacyDefault(cur, legacy string) (string, bool) {
	if !f.exists(cur) && f.exists(legacy) {
		return legacy, true
	}
	return cur, false
}

// FindDisk: the first of dirs holding <name>.img, else dirs[0] (where new
// disk images go).
func (f FS) FindDisk(dirs []string, name string) string {
	for _, d := range dirs {
		if _, err := os.Stat(filepath.Join(f.Root, d, name+".img")); err == nil {
			return d
		}
	}
	return dirs[0]
}
