package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type fakeGW struct {
	mu    sync.Mutex
	calls []string
	creds map[string]string // registry -> user
	tok   string
}

func (f *fakeGW) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	if r.Header.Get("X-Runner-Token") != f.tok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch { // a 1.x registry cache (a 0.2x one: TestRelayFallsBackToLegacyPath)
	case r.Method == http.MethodPost && r.URL.Path == "/_runbox/creds":
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.creds[hostOf(b["registry"])] = b["username"] // the real registry cache normalizes too
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/_runbox/creds/"):
		delete(f.creds, strings.TrimPrefix(r.URL.Path, "/_runbox/creds/"))
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func setup(t *testing.T, gwURL, tok string) string {
	t.Helper()
	h := t.TempDir()
	t.Setenv("HOME", h)
	t.Setenv("GHA_CREDSTORE", "")
	t.Setenv("GHA_REGISTRY_CACHE_URL", "")
	t.Setenv("GHA_REGISTRY_CACHE_TOKEN", "")
	if gwURL != "" {
		d := filepath.Join(h, ".config", "gha")
		_ = os.MkdirAll(d, 0o700)
		_ = os.WriteFile(filepath.Join(d, "registry-cache.env"), []byte("GHA_REGISTRY_CACHE_URL="+gwURL+"\nGHA_REGISTRY_CACHE_TOKEN="+tok+"\n"), 0o600)
	}
	return h
}

func TestStoreGetEraseRelays(t *testing.T) {
	gw := &fakeGW{creds: map[string]string{}, tok: "runnerTOKEN1234567890"}
	srv := httptest.NewServer(gw)
	defer srv.Close()
	h := setup(t, srv.URL, gw.tok)

	in := `{"ServerURL":"https://ghcr.io","Username":"bot","Secret":"s3cret"}`
	if err := run("store", []byte(in), io.Discard); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run("get", []byte("https://ghcr.io"), &out); err != nil {
		t.Fatal(err)
	}
	var e entry
	_ = json.Unmarshal(out.Bytes(), &e)
	if e.Username != "bot" || e.Secret != "s3cret" {
		t.Fatalf("get: %+v", e)
	}
	if gw.creds["ghcr.io"] != "bot" {
		t.Fatalf("not relayed: %v (calls %v)", gw.creds, gw.calls)
	}
	out.Reset()
	if err := run("list", nil, &out); err != nil || !strings.Contains(out.String(), `"https://ghcr.io":"bot"`) {
		t.Fatalf("list: %q %v", out.String(), err)
	}
	if err := run("erase", []byte("https://ghcr.io"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := run("get", []byte("https://ghcr.io"), io.Discard); !errors.Is(err, errNotFound) {
		t.Fatalf("after erase: %v", err)
	}
	if len(gw.creds) != 0 || gw.calls[len(gw.calls)-1] != "DELETE /_runbox/creds/ghcr.io" {
		t.Fatalf("erase not relayed: %v", gw.calls)
	}
	st, _ := os.Stat(filepath.Join(h, ".docker", "gha-credstore.json"))
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("store file mode %v", st.Mode().Perm())
	}
	log, _ := os.ReadFile(filepath.Join(h, ".docker", "gha-credstore.log"))
	if strings.Contains(string(log), "s3cret") {
		t.Fatal("secret in helper log")
	}
}

func TestNoCacheIsPlainStore(t *testing.T) {
	setup(t, "", "")
	if err := run("store", []byte(`{"ServerURL":"docker.io","Username":"u","Secret":"p"}`), io.Discard); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run("get", []byte("docker.io"), &out); err != nil || !strings.Contains(out.String(), `"Username":"u"`) {
		t.Fatalf("plain store: %q %v", out.String(), err)
	}
}

func TestCacheDownNeverFailsLogin(t *testing.T) {
	h := setup(t, "http://127.0.0.1:1", "tokenTOKENtokenTOKEN")
	if err := run("store", []byte(`{"ServerURL":"ghcr.io","Username":"u","Secret":"p"}`), io.Discard); err != nil {
		t.Fatalf("login must succeed with the registry cache down: %v", err)
	}
	log, _ := os.ReadFile(filepath.Join(h, ".docker", "gha-credstore.log"))
	if !strings.Contains(string(log), "relay POST /_runbox/creds failed") {
		t.Fatalf("failure not logged: %s", log)
	}
}

func TestBadInput(t *testing.T) {
	setup(t, "", "")
	if err := run("store", []byte("nope"), io.Discard); err == nil {
		t.Fatal("bad input accepted")
	}
	if err := run("frobnicate", nil, io.Discard); err == nil {
		t.Fatal("unknown command accepted")
	}
}

// The helper as Docker invokes it: command in argv, payload on stdin,
// output on stdout, exit 1 on errors (and on "not found", silently).
func TestMainProtocol(t *testing.T) {
	if os.Getenv("CRED_MAIN") == "1" {
		os.Args = append([]string{"docker-credential-gha"}, strings.Fields(os.Getenv("CRED_ARGS"))...)
		main()
		return
	}
	store := filepath.Join(t.TempDir(), "sub", "creds.json")
	call := func(stdin string, args ...string) (string, string, int) {
		cmd := exec.Command(os.Args[0], "-test.run=TestMainProtocol")
		cmd.Env = append(os.Environ(), "CRED_MAIN=1", "CRED_ARGS="+strings.Join(args, " "), "GHA_CREDSTORE="+store,
			"GHA_REGISTRY_CACHE_URL=", "GHA_REGISTRY_CACHE_TOKEN=", "HOME="+t.TempDir())
		cmd.Stdin = strings.NewReader(stdin)
		var out, errb strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		return out.String(), errb.String(), code
	}
	if _, e, code := call(""); code != 1 || !strings.Contains(e, "usage") {
		t.Fatalf("no command: %d %q", code, e)
	}
	if _, _, code := call(`{"ServerURL":"https://ghcr.io","Username":"u","Secret":"s"}`, "store"); code != 0 {
		t.Fatalf("store exit %d", code)
	}
	if out, _, code := call("https://ghcr.io", "get"); code != 0 || !strings.Contains(out, `"Secret":"s"`) {
		t.Fatalf("get: %d %q", code, out)
	}
	if out, e, code := call("https://nope", "get"); code != 1 || e != "" || !strings.Contains(out, "credentials not found") {
		t.Fatalf("get missing: exit %d stderr %q stdout %q (must be silent on stderr)", code, e, out)
	}
	if out, _, code := call("", "list"); code != 0 || !strings.Contains(out, `"https://ghcr.io":"u"`) {
		t.Fatalf("list: %d %q", code, out)
	}
	if out, _, _ := call("", "version"); !strings.Contains(out, "runbox") {
		t.Fatalf("version %q", out)
	}
	if _, e, code := call("", "bogus"); code != 1 || !strings.Contains(e, "unknown command") {
		t.Fatalf("bogus: %d %q", code, e)
	}
	if st, err := os.Stat(store); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("store file must be 0600: %v", err)
	}
}

func TestStoreErrors(t *testing.T) {
	setup(t, "", "")
	dir := t.TempDir()
	t.Setenv("GHA_CREDSTORE", filepath.Join(dir, "c.json"))
	_ = os.WriteFile(filepath.Join(dir, "c.json"), []byte("{not json"), 0o600)
	var out strings.Builder
	for _, cmd := range []string{"get", "list", "erase"} {
		if err := run(cmd, []byte("x"), &out); err == nil {
			t.Errorf("%s on a corrupt store must fail", cmd)
		}
	}
	if err := run("store", []byte(`{"ServerURL":"r","Username":"u","Secret":"s"}`), &out); err == nil {
		t.Error("store on a corrupt store must fail (not silently overwrite)")
	}
	_ = os.WriteFile(filepath.Join(dir, "c.json"), []byte("  \n"), 0o600)
	if err := run("list", nil, &out); err != nil {
		t.Errorf("empty store file is an empty store: %v", err)
	}
	// store dir not creatable
	blocker := filepath.Join(dir, "file")
	_ = os.WriteFile(blocker, nil, 0o600)
	t.Setenv("GHA_CREDSTORE", filepath.Join(blocker, "c.json"))
	if err := run("store", []byte(`{"ServerURL":"r","Username":"u","Secret":"s"}`), &out); err == nil {
		t.Error("unwritable store must fail")
	}
	t.Setenv("GHA_CREDSTORE", "")
	if p := storePath(); !strings.HasSuffix(p, filepath.Join(".docker", "gha-credstore.json")) {
		t.Errorf("default store path %q", p)
	}
}
