package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/bigbadbyte/runbox/internal/configuration"

	"github.com/bigbadbyte/runbox/internal/config"
)

// rfc GHA-029 phase 3: the bootstrap fetch and the parent watcher. The git
// path runs against a local bare repository (file:// is refused by the
// source, so a git source is exercised through the registry with a stub
// type; the real git client is covered in libs/go/configuration/git).

// stubRemote is a source type "stub" serving docs per url@ref:path.
type stubRemote struct {
	mu   sync.Mutex
	docs map[string]string
	down bool
}

func (s *stubRemote) register(t *testing.T) {
	t.Helper()
	configuration.RegisterSource("stub", func(m map[string]any) (configuration.Source, error) {
		return &stubSrc{r: s, key: m["url"].(string) + "@" + str(m["ref"]) + ":" + str(m["path"])}, nil
	})
}

func str(v any) string { s, _ := v.(string); return s }

type stubSrc struct {
	r   *stubRemote
	key string
}

func (s *stubSrc) Name() string { return "stub:" + s.key }
func (s *stubSrc) Fetch(context.Context) ([]byte, string, error) {
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	if s.r.down {
		return nil, "", os.ErrDeadlineExceeded
	}
	d, ok := s.r.docs[s.key]
	if !ok {
		return nil, "", os.ErrNotExist
	}
	return []byte(d), "", nil
}

func stubCS(url string) config.ConfigSource {
	return config.ConfigSource{Src: config.SrcConfig{Type: "stub", URL: url, Path: "gha.yaml"}}
}

func TestFetchAtStart(t *testing.T) {
	r := &stubRemote{docs: map[string]string{"https://github.com/o/cfg@:gha.yaml": "maxRunners: 7\n"}}
	r.register(t)
	path := filepath.Join(t.TempDir(), "etc", "config.yaml")
	cs := stubCS("https://github.com/o/cfg")
	if err := fetchAtStart(context.Background(), cs, path, discard()); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	st, _ := os.Stat(path)
	side, _ := os.ReadFile(path + ".src")
	if string(b) != "maxRunners: 7\n" || st.Mode().Perm() != 0o600 || !strings.Contains(string(side), "github.com/o/cfg") {
		t.Fatalf("mirror: %q %v %q", b, st.Mode().Perm(), side)
	}
	// source down: the earlier copy is used
	r.down = true
	if err := fetchAtStart(context.Background(), cs, path, discard()); err != nil {
		t.Fatalf("fallback: %v", err)
	}
	// down and no copy: refused
	if err := fetchAtStart(context.Background(), cs, filepath.Join(t.TempDir(), "none.yaml"), discard()); err == nil ||
		!strings.Contains(err.Error(), "no earlier copy") {
		t.Fatalf("no copy: %v", err)
	}
	// no source configured: nothing to do
	if err := fetchAtStart(context.Background(), config.ConfigSource{}, path, discard()); err != nil {
		t.Fatal(err)
	}
}

func TestOwnedDocSourceChecks(t *testing.T) {
	(&stubRemote{}).register(t)
	cases := map[string]config.ConfigSource{
		"no -config":         stubCS("https://github.com/o/cfg"),
		"outside origins":    {Src: config.SrcConfig{Type: "stub", URL: "https://github.com/o/cfg", Path: "a", Origins: []string{`https://gitlab\.com/.*`}}},
		"missing secretFile": {Src: config.SrcConfig{Type: "stub", URL: "https://github.com/o/cfg", Path: "a", SecretFile: "/nonexistent/tok"}},
		"invalid":            {Src: config.SrcConfig{Type: "stub", URL: "https://github.com/o/cfg"}},
	}
	for name, cs := range cases {
		path := filepath.Join(t.TempDir(), "c.yaml")
		if name == "no -config" {
			path = ""
		}
		if _, _, err := ownedDocSource(cs, path, discard()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if s, ms, err := ownedDocSource(config.ConfigSource{}, "/x.yaml", discard()); err != nil || ms != nil || s.Name() != "file:/x.yaml" {
		t.Fatal("no source: the -config file", err)
	}
	tok := filepath.Join(t.TempDir(), "tok")
	_ = os.WriteFile(tok, []byte("s3cr3t\n"), 0o600)
	sec, err := srcSecret(config.SrcConfig{SecretFile: tok})
	if err != nil || sec != "s3cr3t\n" {
		t.Fatal(sec, err)
	}
	if sec, _ := srcSecret(config.SrcConfig{Secret: "env"}); sec != "env" {
		t.Fatal(sec)
	}
	if sec, _ := srcSecret(config.SrcConfig{}); sec != nil {
		t.Fatal("public repo: no secret")
	}
}

// The parent watcher: a live-class change is written for the child and
// SIGHUPs it; a restart-class change SIGTERMs it and asks for a restart.
func TestParentWatch(t *testing.T) {
	key := writeTestKey(t)
	base := "url: https://github.com/x\nname: ci\napp: {clientID: Iv1, installationID: 1, privateKeyFile: " + key + "}\nmaxRunners: 2\n"
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	_ = os.WriteFile(cfg, []byte(base), 0o600)
	resolve := resolveBytes(t)
	first, err := resolve([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	w, err := newParentWatch(watchSpec{cfgPath: cfg, docFile: filepath.Join(dir, "run", "document.yaml"), gid: os.Getgid(), resolve: resolve}, first, discard())
	if err != nil {
		t.Fatal(err)
	}
	var sigs []os.Signal
	w.signal = func(s os.Signal) error { sigs = append(sigs, s); return nil }
	_ = os.WriteFile(cfg, []byte(strings.Replace(base, "maxRunners: 2", "minRunners: 1\nmaxRunners: 2", 1)), 0o600)
	_ = w.doc.Load(context.Background())
	doc, _ := os.ReadFile(w.docFile)
	if len(sigs) != 1 || sigs[0] != syscall.SIGHUP || !strings.Contains(string(doc), "minRunners: 1") || w.restarting() {
		t.Fatalf("live change: sigs=%v doc=%q", sigs, doc)
	}
	_ = os.WriteFile(cfg, []byte(base+"logFormat: json\n"), 0o600)
	_ = w.doc.Load(context.Background())
	if len(sigs) != 2 || sigs[1] != syscall.SIGTERM || !w.restarting() {
		t.Fatalf("restart change: sigs=%v", sigs)
	}
	st, _ := os.Stat(w.docFile)
	if st.Mode().Perm() != 0o640 {
		t.Fatalf("doc mode %v", st.Mode().Perm())
	}
	// invalid: nothing written, no signal
	_ = os.WriteFile(cfg, []byte(base+"minRunners: 9\n"), 0o600)
	_ = w.doc.Load(context.Background())
	if len(sigs) != 2 {
		t.Fatal("invalid change signalled")
	}
}
