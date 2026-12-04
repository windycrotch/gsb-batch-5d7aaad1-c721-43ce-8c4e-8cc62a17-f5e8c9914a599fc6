package regcache

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestControlSocketRegisterSyncStats(t *testing.T) {
	rs := NewRunners()
	st, _ := OpenStore(t.TempDir(), nil)
	g := New(Options{Registries: []string{"ghcr.io"}}, rs, st)
	sock := filepath.Join(t.TempDir(), "gw.sock")
	ln, err := ListenUnix(sock, 0o660)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: Control(rs, g, st, func() int64 { return 1234 })}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Close() })

	c := NewClient(sock)
	ctx := context.Background()
	if err := c.Register(ctx, tokA); err != nil {
		t.Fatal(err)
	}
	if err := c.Register(ctx, "short"); err == nil {
		t.Fatal("short token must be rejected")
	}
	if !rs.Known(tokA) {
		t.Fatal("not registered")
	}
	rs.SetCreds(tokA, "ghcr.io", Creds{Username: "u", Secret: "s"})
	if err := c.Sync(ctx, []string{tokA, tokB}); err != nil {
		t.Fatal(err)
	}
	if rs.Len() != 2 || func() bool { a, _ := rs.auth(tokA, "ghcr.io"); return a == nil }() {
		t.Fatal("sync must keep existing runners' state and add new ones")
	}
	if err := c.Sync(ctx, []string{tokB}); err != nil {
		t.Fatal(err)
	}
	if rs.Known(tokA) || !rs.Known(tokB) {
		t.Fatal("sync must drop runners not in the set")
	}
	if err := c.Unregister(ctx, tokB); err != nil {
		t.Fatal(err)
	}
	m, err := c.Stats(ctx)
	if err != nil || m["runners"] != 0 || m["limitBytes"] != 1234 {
		t.Fatalf("stats: %v %v", m, err)
	}
}

func TestCredsRelayOnlyForOwnToken(t *testing.T) {
	rs := NewRunners()
	st, _ := OpenStore(t.TempDir(), nil)
	g := New(Options{Registries: []string{"ghcr.io"}}, rs, st)
	srv := httptest.NewServer(Public(g, rs))
	t.Cleanup(srv.Close)
	rs.Register(tokA)
	post := func(tok, body string) int {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/_gha/creds", strings.NewReader(body))
		req.Header.Set("X-Runner-Token", tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post(tokA, `{"registry":"https://ghcr.io","username":"u","secret":"s"}`); code != 204 {
		t.Fatalf("relay: %d", code)
	}
	if _, ok := rs.by[tokA].creds["ghcr.io"]; !ok {
		t.Fatal("creds not stored under normalized registry")
	}
	if code := post(tokB, `{"registry":"ghcr.io","username":"u","secret":"s"}`); code != 401 {
		t.Fatalf("unknown runner relay: want 401, got %d", code)
	}
	if code := post(tokA, `not json`); code != 400 {
		t.Fatalf("bad body: %d", code)
	}
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/_gha/creds/ghcr.io", nil)
	req.Header.Set("X-Runner-Token", tokA)
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if _, ok := rs.by[tokA].creds["ghcr.io"]; ok || resp.StatusCode != 204 {
		t.Fatalf("delete creds: %d", resp.StatusCode)
	}
	// control endpoints are NOT reachable on the public listener
	req, _ = http.NewRequest(http.MethodPut, srv.URL+"/runners/"+tokB, nil)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if rs.Known(tokB) {
		t.Fatal("runner registration reachable on the public listener")
	}
}

// Runner images up to 0.23.0 relay to /_gha/creds, 1.x images to
// /_runbox/creds: the cache serves both (rfc RBX-001).
func TestCredsRelayBothPaths(t *testing.T) {
	rs := NewRunners()
	st, _ := OpenStore(t.TempDir(), nil)
	g := New(Options{Registries: []string{"ghcr.io"}}, rs, st)
	srv := httptest.NewServer(Public(g, rs))
	t.Cleanup(srv.Close)
	rs.Register(tokA)
	for _, p := range []string{"/_runbox/creds", "/_gha/creds"} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+p, strings.NewReader(`{"registry":"ghcr.io","username":"u","secret":"s"}`))
		req.Header.Set("X-Runner-Token", tokA)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 204 {
			t.Fatalf("POST %s: %d", p, resp.StatusCode)
		}
		req, _ = http.NewRequest(http.MethodDelete, srv.URL+p+"/ghcr.io", nil)
		req.Header.Set("X-Runner-Token", tokA)
		resp, _ = http.DefaultClient.Do(req)
		resp.Body.Close()
		if resp.StatusCode != 204 {
			t.Fatalf("DELETE %s: %d", p, resp.StatusCode)
		}
	}
}
