// Package local implements a ResourceBackend that stores resources as files
// on the local filesystem. It is primarily intended for development and tests,
// but can also be used as a simple single-node production backend.
package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/HugeSpaceship/HugeSpaceship/internal/resources/backends"
)

// Backend stores resource files under a single directory, one file per hash.
// Writes are performed via a temporary file followed by an atomic rename so
// that a failed upload never leaves a partially written object behind.
type Backend struct {
	path string
}

// NewBackend creates a local filesystem backend rooted at path. The root
// directory is created if it does not already exist.
func NewBackend(path string) (*Backend, error) {
	if err := os.MkdirAll(path, 0o755); err != nil {
		return nil, fmt.Errorf("failed to create local resource directory %q: %w", path, err)
	}
	return &Backend{path: path}, nil
}

func (b *Backend) objectPath(hash string) string {
	return filepath.Join(b.path, hash)
}

func (b *Backend) UploadResource(ctx context.Context, hash string, r io.Reader, length int64) error {
	target := b.objectPath(hash)

	// The object already exists: uploading the same hash again must not
	// overwrite or truncate the existing, possibly in-use, object.
	if _, err := os.Stat(target); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	tmp, err := os.CreateTemp(b.path, hash+".upload-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()

	// On any failure path the temporary file is removed so no half-written
	// object survives, even when it sits in the same directory as real objects.
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	written, err := io.Copy(tmp, r)
	if err != nil {
		cleanup()
		return err
	}
	if length >= 0 && written != length {
		cleanup()
		return fmt.Errorf("object smaller than reported size: expected %d bytes, wrote %d bytes", length, written)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}

	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return err
	}

	_ = ctx // the local filesystem does not accept a context; retained for interface parity
	return nil
}

func (b *Backend) GetResource(ctx context.Context, hash string) (io.ReadCloser, error) {
	f, err := os.Open(b.objectPath(hash))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, backends.ResourceNotFound
		}
		return nil, err
	}
	_ = ctx
	return f, nil
}

func (b *Backend) HasResource(ctx context.Context, hash string) (bool, error) {
	_, err := os.Stat(b.objectPath(hash))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func (b *Backend) HasResources(ctx context.Context, hashes []string) ([]string, error) {
	missing := make([]string, 0, len(hashes))
	for _, hash := range hashes {
		exists, err := b.HasResource(ctx, hash)
		if err != nil {
			return nil, err
		}
		if !exists {
			missing = append(missing, hash)
		}
	}
	return missing, nil
}

func (b *Backend) DeleteResource(ctx context.Context, hash string) error {
	err := os.Remove(b.objectPath(hash))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_ = ctx
	return nil
}

var _ backends.ResourceBackend = &Backend{}
