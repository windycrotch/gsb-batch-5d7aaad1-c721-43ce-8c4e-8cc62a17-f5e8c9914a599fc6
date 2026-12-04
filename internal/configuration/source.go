package configuration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"sort"
	"sync"
)

// Source supplies one layer's document. Fetch returns the raw YAML and a
// version (a commit id, a content hash): an unchanged version is not
// re-applied.
type Source interface {
	Name() string
	Fetch(ctx context.Context) (doc []byte, version string, err error)
}

// SourceFactory builds a Source from settings (a source type's options,
// e.g. url/ref/path for git).
type SourceFactory func(settings map[string]any) (Source, error)

var (
	registryMu sync.Mutex
	registry   = map[string]SourceFactory{}
)

// RegisterSource makes a source type available to NewSource (new types are
// added by registration; rfc CFG-001 §5).
func RegisterSource(typ string, f SourceFactory) {
	registryMu.Lock()
	defer registryMu.Unlock()
	registry[typ] = f
}

// SourceTypes lists the registered source types, sorted.
func SourceTypes() []string {
	registryMu.Lock()
	defer registryMu.Unlock()
	out := make([]string, 0, len(registry))
	for t := range registry {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// NewSource builds a registered source type.
func NewSource(typ string, settings map[string]any) (Source, error) {
	registryMu.Lock()
	f, ok := registry[typ]
	registryMu.Unlock()
	if !ok {
		return nil, fmt.Errorf("configuration: unknown source type %q (have %v)", typ, SourceTypes())
	}
	return f(settings)
}

// FileSource reads a local YAML file; its version is the content hash.
type FileSource struct{ Path string }

func (f FileSource) Name() string { return "file:" + f.Path }

func (f FileSource) Fetch(context.Context) ([]byte, string, error) {
	b, err := os.ReadFile(f.Path)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(b)
	return b, hex.EncodeToString(sum[:8]), nil
}

// DocSource is a fixed in-memory document (tests, pushed documents). Set
// replaces it; the next Load applies it.
type DocSource struct {
	ID string
	mu sync.Mutex
	b  []byte
}

func (d *DocSource) Name() string { return "doc:" + d.ID }

// SetDoc replaces the document.
func (d *DocSource) SetDoc(b []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.b = append([]byte(nil), b...)
}

func (d *DocSource) Fetch(context.Context) ([]byte, string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	sum := sha256.Sum256(d.b)
	return append([]byte(nil), d.b...), hex.EncodeToString(sum[:8]), nil
}

func init() {
	RegisterSource("file", func(s map[string]any) (Source, error) {
		p, _ := s["path"].(string)
		if p == "" {
			return nil, fmt.Errorf("configuration: file source needs path")
		}
		return FileSource{Path: p}, nil
	})
}
