package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// The cache of a 0.2x daemon serves only /_gha/creds: the helper of a 1.x
// image falls back to it on 404 (rfc RBX-001).
func TestRelayFallsBackToLegacyPath(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if r.URL.Path == "/_gha/creds" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("RUNBOX_REGISTRY_CACHE_URL", srv.URL)
	t.Setenv("RUNBOX_REGISTRY_CACHE_TOKEN", "tok")
	relay(http.MethodPost, credsPath, map[string]string{"registry": "ghcr.io"})
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 2 || paths[0] != "POST /_runbox/creds" || paths[1] != "POST /_gha/creds" {
		t.Fatalf("paths %q", paths)
	}
}

func TestCacheConfReadsRunboxThenLegacyNames(t *testing.T) {
	h := t.TempDir()
	t.Setenv("HOME", h)
	d := filepath.Join(h, ".config", "gha")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(d, "registry-cache.env"), []byte("RUNBOX_REGISTRY_CACHE_URL=http://n\nRUNBOX_REGISTRY_CACHE_TOKEN=nt\n"), 0o600)
	if u, k := cacheConf(); u != "http://n" || k != "nt" {
		t.Fatalf("%q %q", u, k)
	}
	_ = os.WriteFile(filepath.Join(d, "registry-cache.env"), []byte("GHA_REGISTRY_CACHE_URL=http://o\nGHA_REGISTRY_CACHE_TOKEN=ot\n"), 0o600)
	if u, k := cacheConf(); u != "http://o" || k != "ot" {
		t.Fatalf("legacy file: %q %q", u, k)
	}
}
