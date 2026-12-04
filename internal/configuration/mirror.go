package configuration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Mirror wraps a Source: after each successful fetch it writes the raw
// document atomically to Path (0600) and a sidecar Path+".src" (source,
// version, time; never secrets). If the source fails, Fetch returns the
// last mirrored document when FallbackOnError is set, so a process can
// start without the remote (rfc CFG-001 §5).
type Mirror struct {
	Source          Source
	Path            string
	FallbackOnError bool
	now             func() time.Time
}

func (m *Mirror) Name() string { return m.Source.Name() }

func (m *Mirror) Fetch(ctx context.Context) ([]byte, string, error) {
	doc, ver, err := m.Source.Fetch(ctx)
	if err != nil {
		if m.FallbackOnError {
			if b, rerr := os.ReadFile(m.Path); rerr == nil {
				return b, "", fmt.Errorf("%w (using the mirrored %s)", err, m.Path)
			}
		}
		return nil, "", err
	}
	if _, perr := parseDoc(doc); perr == nil {
		if werr := m.write(doc, ver); werr != nil {
			return doc, ver, fmt.Errorf("configuration: mirror %s: %w", m.Path, werr)
		}
	}
	return doc, ver, nil
}

func (m *Mirror) write(doc []byte, ver string) error {
	if err := writeAtomic(m.Path, doc); err != nil {
		return err
	}
	now := time.Now
	if m.now != nil {
		now = m.now
	}
	side := fmt.Sprintf("source: %q\nversion: %q\nfetched: %q\n", redact(m.Source.Name()), ver, now().UTC().Format(time.RFC3339))
	return writeAtomic(m.Path+".src", []byte(side))
}

// writeAtomic: temp file in the same dir, fsync, rename; 0600.
func writeAtomic(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
