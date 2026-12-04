// Package blob is a content-addressed file store: a file lives at
// <root>/<first two hex digits of its SHA-256>/<SHA-256 hex>.
package blob

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"imece/internal/proto"
)

// Errors a caller can tell apart.
var (
	ErrNotFound = errors.New("blob: no such blob")
	ErrMismatch = errors.New("blob: content does not match the expected hash")
	ErrTooLarge = errors.New("blob: larger than the size limit")
	ErrBadHash  = errors.New("blob: not a SHA-256 hex digest")
)

// Store is a blob directory. It is safe for concurrent use.
type Store struct{ root string }

// New returns the store rooted at root; the directory is created on first write.
func New(root string) *Store { return &Store{root: root} }

// ValidSHA reports whether s is a lower-case SHA-256 hex digest.
func ValidSHA(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (s *Store) path(sha string) (string, error) {
	if !ValidSHA(sha) {
		return "", ErrBadHash
	}
	return filepath.Join(s.root, sha[:2], sha), nil
}

// Put stores the reader's content. A non-empty wantSHA must equal the
// content's hash; more than maxBytes (when positive) is refused. It returns
// the hash and size. Storing a blob that already exists is not an error.
func (s *Store) Put(r io.Reader, wantSHA string, maxBytes int64) (sha string, size int64, err error) {
	if wantSHA != "" && !ValidSHA(wantSHA) {
		return "", 0, ErrBadHash
	}
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return "", 0, err
	}
	tmp, err := os.CreateTemp(s.root, "incoming-*")
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(tmp.Name())
	sha, size, err = copyHashed(tmp, r, maxBytes)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", 0, err
	}
	if wantSHA != "" && sha != wantSHA {
		return "", 0, ErrMismatch
	}
	dst, _ := s.path(sha)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", 0, err
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		if _, serr := os.Stat(dst); serr != nil { // a concurrent identical put may hold the name on Windows
			return "", 0, err
		}
	}
	return sha, size, nil
}

func copyHashed(w io.Writer, r io.Reader, maxBytes int64) (string, int64, error) {
	h := sha256.New()
	src := r
	if maxBytes > 0 {
		src = io.LimitReader(r, maxBytes+1)
	}
	n, err := io.Copy(io.MultiWriter(w, h), src)
	if err != nil {
		return "", n, err
	}
	if maxBytes > 0 && n > maxBytes {
		return "", n, fmt.Errorf("%w (%d bytes)", ErrTooLarge, maxBytes)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// Open opens a stored blob for reading.
func (s *Store) Open(sha string) (*os.File, error) {
	p, err := s.path(sha)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	return f, err
}

// Stat returns the stored size of a blob.
func (s *Store) Stat(sha string) (int64, error) {
	p, err := s.path(sha)
	if err != nil {
		return 0, err
	}
	fi, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// Has reports whether the blob is stored.
func (s *Store) Has(sha string) bool {
	_, err := s.Stat(sha)
	return err == nil
}

// AddFile stores a local file and returns a reference named after the file's
// base name. Callers wanting another name set it on the result.
func (s *Store) AddFile(path string) (proto.BlobRef, error) {
	f, err := os.Open(path)
	if err != nil {
		return proto.BlobRef{}, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return proto.BlobRef{}, err
	} else if fi.IsDir() {
		return proto.BlobRef{}, fmt.Errorf("blob: %s is a directory", path)
	}
	sha, size, err := s.Put(f, "", 0)
	if err != nil {
		return proto.BlobRef{}, err
	}
	return proto.BlobRef{Name: filepath.Base(path), SHA256: sha, Size: size}, nil
}
