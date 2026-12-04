package git

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Object types (pack type numbers).
const (
	objCommit = 1
	objTree   = 2
	objBlob   = 3
	objTag    = 4
)

var typeNames = map[int]string{objCommit: "commit", objTree: "tree", objBlob: "blob", objTag: "tag"}

// hashAlgo: sha1 (default) or sha256 repositories.
type hashAlgo struct {
	name string
	size int
}

var (
	sha1Algo   = hashAlgo{"sha1", 20}
	sha256Algo = hashAlgo{"sha256", 32}
)

// id computes the object id of (type, data).
func (h hashAlgo) id(typ int, data []byte) string {
	hdr := typeNames[typ] + " " + strconv.Itoa(len(data)) + "\x00"
	if h.size == 32 {
		s := sha256.New()
		s.Write([]byte(hdr))
		s.Write(data)
		return hex.EncodeToString(s.Sum(nil))
	}
	s := sha1.New()
	s.Write([]byte(hdr))
	s.Write(data)
	return hex.EncodeToString(s.Sum(nil))
}

type object struct {
	typ  int
	data []byte
}

// commitTree returns the tree id of a commit.
func commitTree(data []byte) (string, error) {
	line, _, _ := bytes.Cut(data, []byte("\n"))
	if !bytes.HasPrefix(line, []byte("tree ")) {
		return "", errors.New("git: commit without a tree line")
	}
	return string(line[5:]), nil
}

// tagTarget returns the object id an annotated tag points to.
func tagTarget(data []byte) (string, error) {
	line, _, _ := bytes.Cut(data, []byte("\n"))
	if !bytes.HasPrefix(line, []byte("object ")) {
		return "", errors.New("git: tag without an object line")
	}
	return string(line[7:]), nil
}

// treeEntry finds name in a tree: its mode and id.
func treeEntry(data []byte, name string, h hashAlgo) (mode, id string, err error) {
	for len(data) > 0 {
		sp := bytes.IndexByte(data, ' ')
		nul := bytes.IndexByte(data, 0)
		if sp < 0 || nul < sp || len(data) < nul+1+h.size {
			return "", "", errors.New("git: malformed tree")
		}
		m, n := string(data[:sp]), string(data[sp+1:nul])
		raw := data[nul+1 : nul+1+h.size]
		data = data[nul+1+h.size:]
		if n == name {
			return m, hex.EncodeToString(raw), nil
		}
	}
	return "", "", fmt.Errorf("git: %q not found", name)
}

// walk resolves path from a root tree id through objs; returns the blob id.
func walk(objs map[string]object, rootTree, path string, h hashAlgo) (string, error) {
	cur := rootTree
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i, part := range parts {
		t, ok := objs[cur]
		if !ok || t.typ != objTree {
			return "", fmt.Errorf("git: tree %s missing from the fetch", short(cur))
		}
		mode, id, err := treeEntry(t.data, part, h)
		if err != nil {
			return "", fmt.Errorf("git: path %s: %q not found", path, strings.Join(parts[:i+1], "/"))
		}
		last := i == len(parts)-1
		switch {
		case last && strings.HasPrefix(mode, "100"):
			return id, nil
		case last:
			return "", fmt.Errorf("git: path %s is not a regular file (mode %s)", path, mode)
		case mode != "40000":
			return "", fmt.Errorf("git: path %s: %q is not a directory", path, strings.Join(parts[:i+1], "/"))
		}
		cur = id
	}
	return "", fmt.Errorf("git: empty path")
}

func sha1Sum(b []byte) [20]byte   { return sha1.Sum(b) }
func sha256Sum(b []byte) [32]byte { return sha256.Sum256(b) }

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
