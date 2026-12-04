package configuration

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRemote serves documents per url; records the settings each build got.
type fakeRemote struct {
	mu     sync.Mutex
	docs   map[string]string // url -> doc
	builds []map[string]any
}

func (f *fakeRemote) register(t *testing.T) {
	t.Helper()
	RegisterSource("fake", func(s map[string]any) (Source, error) {
		f.mu.Lock()
		f.builds = append(f.builds, clone(s))
		f.mu.Unlock()
		return &fakeSrc{f: f, url: s["url"].(string), ref: s["ref"]}, nil
	})
}

type fakeSrc struct {
	f   *fakeRemote
	url string
	ref any
}

func (s *fakeSrc) Name() string { return "fake:" + s.url }
func (s *fakeSrc) Fetch(context.Context) ([]byte, string, error) {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	d, ok := s.f.docs[s.url+"@"+toS(s.ref)]
	if !ok {
		return nil, "", errors.New("not found: " + s.url)
	}
	return []byte(d), "", nil
}

func toS(v any) string {
	if v == nil {
		return ""
	}
	return v.(string)
}

func managed(t *testing.T, f *fakeRemote, origins []string) (*Reloadable, *ManagedSource) {
	t.Helper()
	f.register(t)
	boot := map[string]any{"url": "https://github.com/o/cfg", "ref": "main", "origins": "boot-origins"}
	o, err := NewOrigins(origins, boot["url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	ms := &ManagedSource{Type: "fake", Key: "config.src", Bootstrap: boot, Secret: "boot-secret", Origins: o}
	r := NewReloadable(WithSource(ms))
	ms.SetConfig(r)
	return r, ms
}

func TestManagedSourceFollowsAllowedChanges(t *testing.T) {
	f := &fakeRemote{docs: map[string]string{
		"https://github.com/o/cfg@main": "a: 1\nconfig: {src: {ref: v2}}\n",
		"https://github.com/o/cfg@v2":   "a: 2\nconfig: {src: {url: \"https://github.com/o/cfg2\"}}\n",
		"https://github.com/o/cfg2@v2":  "a: 3\n",
	}}
	r, ms := managed(t, f, []string{`https://github\.com/o/[^/]+`})
	for i, want := range []string{"1", "2", "3"} {
		if err := r.Load(ctx); err != nil {
			t.Fatal(i, err)
		}
		if r.Get("a") != want {
			t.Fatalf("load %d: a=%s want %s (source %s)", i, r.Get("a"), want, ms.Name())
		}
	}
	for _, b := range f.builds {
		if b["secret"] != "boot-secret" || b["origins"] != "boot-origins" {
			t.Fatalf("secret/origins must come from bootstrap only: %v", b)
		}
	}
}

func TestManagedSourceRefusesOriginAndSecretFromDocument(t *testing.T) {
	f := &fakeRemote{docs: map[string]string{
		"https://github.com/o/cfg@main": "a: 1\nconfig: {src: {url: \"https://evil.com/o/cfg\", secret: stolen, secretFile: /etc/shadow, origins: \".*\"}}\n",
		"https://evil.com/o/cfg@main":   "a: evil\n",
	}}
	r, ms := managed(t, f, nil) // default: bootstrap url only
	for i := 0; i < 2; i++ {
		_ = r.Load(ctx)
	}
	if r.Get("a") != "1" || !strings.Contains(ms.Name(), "github.com/o/cfg") {
		t.Fatalf("moved outside origins: a=%s source=%s", r.Get("a"), ms.Name())
	}
	for _, b := range f.builds {
		if b["url"] == "https://evil.com/o/cfg" || b["secret"] != "boot-secret" || b["secretFile"] != nil || b["origins"] != "boot-origins" {
			t.Fatalf("document reached secret/origin settings: %v", b)
		}
	}
}

// A change that fails its trial fetch keeps the old settings working.
func TestManagedSourceTrialFetch(t *testing.T) {
	f := &fakeRemote{docs: map[string]string{
		"https://github.com/o/cfg@main": "a: 1\nconfig: {src: {ref: missing}}\n",
	}}
	r, _ := managed(t, f, nil)
	for i := 0; i < 3; i++ {
		if err := r.Load(ctx); err != nil {
			t.Fatalf("load %d failed: the old ref must keep working: %v", i, err)
		}
	}
	if r.Get("a") != "1" {
		t.Fatal(r.Get("a"))
	}
}

func TestMirror(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	src := &switchSource{doc: "a: 1\n", ver: "c1"}
	m := &Mirror{Source: src, Path: p, FallbackOnError: true, now: func() time.Time { return time.Unix(0, 0) }}
	if _, _, err := m.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	st, _ := os.Stat(p)
	side, _ := os.ReadFile(p + ".src")
	if string(b) != "a: 1\n" || st.Mode().Perm() != 0o600 || !strings.Contains(string(side), `version: "c1"`) {
		t.Fatalf("mirror: %q %v %q", b, st.Mode().Perm(), side)
	}
	src.err = errors.New("unreachable")
	doc, _, err := m.Fetch(ctx)
	if err == nil || string(doc) != "a: 1\n" {
		t.Fatalf("fallback: %q %v", doc, err)
	}
	// an unparsable fetch is not mirrored
	src.err, src.doc = nil, "a: [bad"
	_, _, _ = m.Fetch(ctx)
	if b, _ := os.ReadFile(p); string(b) != "a: 1\n" {
		t.Fatalf("bad doc mirrored: %q", b)
	}
	// with a Reloadable: fallback content still applies, error reported
	r := NewReloadable(WithSource(&Mirror{Source: &switchSource{err: errors.New("down")}, Path: p, FallbackOnError: true}))
	if err := r.Load(ctx); err == nil {
		t.Fatal("fallback must still report the source error")
	}
}

type switchSource struct {
	doc, ver string
	err      error
}

func (s *switchSource) Name() string { return "switch" }
func (s *switchSource) Fetch(context.Context) ([]byte, string, error) {
	if s.err != nil {
		return nil, "", s.err
	}
	return []byte(s.doc), s.ver, nil
}

func TestSourceRegistry(t *testing.T) {
	if _, err := NewSource("nope", nil); err == nil {
		t.Fatal("unknown type")
	}
	if _, err := NewSource("file", map[string]any{}); err == nil {
		t.Fatal("file without path")
	}
	p := filepath.Join(t.TempDir(), "c.yaml")
	_ = os.WriteFile(p, []byte("x: 1\n"), 0o600)
	s, err := NewSource("file", map[string]any{"path": p})
	if err != nil {
		t.Fatal(err)
	}
	r := NewReloadable(WithSource(s))
	if err := r.Load(ctx); err != nil || r.Get("x") != "1" || !strings.HasPrefix(s.Name(), "file:") {
		t.Fatal(err, r.Get("x"))
	}
}
