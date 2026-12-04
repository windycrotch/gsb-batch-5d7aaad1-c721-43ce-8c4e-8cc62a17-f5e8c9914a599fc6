package blob

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"imece/internal/proto"
)

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func TestPutStoresUnderItsHashAndIsIdempotent(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "blobs"))
	data := []byte("hello blob")
	for range 2 {
		sha, size, err := s.Put(bytes.NewReader(data), sum(data), 0)
		if err != nil || sha != sum(data) || size != int64(len(data)) {
			t.Fatalf("put: %s %d %v", sha, size, err)
		}
	}
	if !s.Has(sum(data)) {
		t.Fatal("blob missing")
	}
	f, err := s.Open(sum(data))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got, _ := io.ReadAll(f); !bytes.Equal(got, data) {
		t.Fatalf("content %q", got)
	}
	if want := filepath.Join(s.root, sum(data)[:2], sum(data)); f.Name() != want {
		t.Fatalf("path %s, want %s", f.Name(), want)
	}
	if n, _ := s.Stat(sum(data)); n != int64(len(data)) {
		t.Fatalf("stat %d", n)
	}
	entries, _ := os.ReadDir(s.root)
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}
}

func TestPutRefusesAWrongHashAndAnOversizeBody(t *testing.T) {
	s := New(t.TempDir())
	if _, _, err := s.Put(strings.NewReader("a"), sum([]byte("b")), 0); !errors.Is(err, ErrMismatch) {
		t.Fatalf("mismatch: %v", err)
	}
	if s.Has(sum([]byte("a"))) || s.Has(sum([]byte("b"))) {
		t.Fatal("a refused body was stored")
	}
	if _, _, err := s.Put(strings.NewReader("0123456789"), "", 9); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversize: %v", err)
	}
	if _, _, err := s.Put(strings.NewReader("012345678"), "", 9); err != nil {
		t.Fatalf("exactly at the limit: %v", err)
	}
	if _, _, err := s.Put(strings.NewReader("x"), "not-a-hash", 0); !errors.Is(err, ErrBadHash) {
		t.Fatalf("bad hash: %v", err)
	}
	if _, err := s.Open(strings.Repeat("0", 64)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("open of a missing blob: %v", err)
	}
	if _, err := s.Open("../../etc/passwd"); !errors.Is(err, ErrBadHash) {
		t.Fatalf("open of a path: %v", err)
	}
}

func TestAddFileNamesTheRefAfterTheFile(t *testing.T) {
	s := New(t.TempDir())
	p := filepath.Join(t.TempDir(), "notes.md")
	if err := os.WriteFile(p, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref, err := s.AddFile(p)
	if err != nil || ref != (proto.BlobRef{Name: "notes.md", SHA256: sum([]byte("abc")), Size: 3}) {
		t.Fatalf("ref %+v %v", ref, err)
	}
	if _, err := s.AddFile(filepath.Dir(p)); err == nil {
		t.Fatal("a directory was added")
	}
}

func TestValidName(t *testing.T) {
	good := []string{"a.txt", "dir/sub/file.md", "naïve/dosya-ğ.txt", "con_x", "console.log", "a b/c", "COM10", ".hidden", "x..y"}
	bad := []string{
		"", "/abs", "a//b", "a/", "./a", "a/./b", "../a", "a/../b", "a\\b", "C:/x", "a:b", "a\x00b", "a\nb", "a\x7fb",
		"CON", "con", "Nul.txt", "dir/aux.tar.gz", "COM1", "lpt9.txt", "com5 .txt", "a.", "a /b", "dir/a ", "a*b", "a?b",
		"\xff", strings.Repeat("a", MaxSegmentLen+1), strings.Repeat("a/", MaxNameLen),
	}
	for _, n := range good {
		if err := ValidName(n); err != nil {
			t.Errorf("%q refused: %v", n, err)
		}
	}
	for _, n := range bad {
		if err := ValidName(n); !errors.Is(err, ErrBadName) {
			t.Errorf("%q accepted", n)
		}
	}
}

func TestValidNamesRefusesCollisions(t *testing.T) {
	refs := func(names ...string) []proto.BlobRef {
		out := []proto.BlobRef{}
		for _, n := range names {
			out = append(out, proto.BlobRef{Name: n})
		}
		return out
	}
	if err := ValidNames(refs("a.txt", "b/c.txt", "B/d.txt")); err != nil {
		t.Fatalf("distinct files: %v", err)
	}
	for _, c := range [][]string{
		{"Readme.md", "README.MD"}, {"a", "a"}, {"dir/x", "DIR"}, {"a", "a/b"}, {"a/b", "A"}, {"ok", "bad\\name"},
	} {
		if err := ValidNames(refs(c...)); !errors.Is(err, ErrBadName) {
			t.Errorf("%q accepted", c)
		}
	}
	if err := ValidNames(make([]proto.BlobRef, MaxFiles+1)); !errors.Is(err, ErrBadName) {
		t.Errorf("too many files: %v", err)
	}
}
