package launcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"imece/internal/localapi"
	"imece/internal/node"
)

// fakeRun stands in for the node: it holds the node's lock and writes a
// local.json like the real one does, says it is ready and waits to be stopped. fail fails the node in dir;
// a node in another folder (the worker) runs.
func fakeRun(dir string, fail error) RunFunc {
	return func(ctx context.Context, runDir string, _ int, ready func(http.Handler)) error {
		if fail != nil && runDir == dir {
			return fail
		}
		unlock, err := node.Lock(runDir)
		if err != nil {
			return err
		}
		defer unlock()
		path := filepath.Join(runDir, localapi.FileName)
		if err := writeLocal(path); err != nil {
			return err
		}
		ready(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]string{"path": r.URL.Path, "bodylen": strconv.Itoa(int(r.ContentLength))})
		}))
		<-ctx.Done()
		return removeLocal(path)
	}
}

type fixture struct {
	t   *testing.T
	s   *Server
	dir string
	cl  *http.Client
}

func newFixture(t *testing.T, fail error) *fixture {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "node")
	s, err := New(Options{Dir: dir, DefName: "box", Run: fakeRun(dir, fail)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = s.Serve(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return &fixture{t: t, s: s, dir: dir, cl: &http.Client{}}
}

func (f *fixture) do(method, path, token, host string, body any) (int, map[string]any, string) {
	f.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, "http://"+f.s.ln.Addr().String()+Prefix+path, rd)
	if err != nil {
		f.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := f.cl.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	var raw bytes.Buffer
	_, _ = raw.ReadFrom(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw.Bytes(), &out)
	return resp.StatusCode, out, raw.String()
}

func (f *fixture) ok(method, path string, body any) map[string]any {
	f.t.Helper()
	code, out, raw := f.do(method, path, f.s.token, "", body)
	if code != 200 {
		f.t.Fatalf("%s %s: %d %s", method, path, code, raw)
	}
	return out
}

func (f *fixture) status(method, path string, body any) (int, string) {
	f.t.Helper()
	code, out, _ := f.do(method, path, f.s.token, "", body)
	msg, _ := out["error"].(string)
	return code, msg
}

func TestGuards(t *testing.T) {
	f := newFixture(t, nil)
	if code, _, _ := f.do("GET", "/state", "", "", nil); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, _, _ := f.do("GET", "/state", "wrong", "", nil); code != 401 {
		t.Fatalf("wrong token: %d", code)
	}
	if code, _, _ := f.do("GET", "/state", f.s.token, "evil.example:80", nil); code != 403 {
		t.Fatalf("rebinding host: %d", code)
	}
	if code, _, _ := f.do("GET", "/state", f.s.token, "", nil); code != 200 {
		t.Fatalf("good request: %d", code)
	}
}

func TestMakeANetworkAndRunIt(t *testing.T) {
	f := newFixture(t, nil)
	st := f.ok("GET", "/state", nil)
	if st["configured"] != false || st["default_name"] != "box" {
		t.Fatalf("fresh state: %v", st)
	}
	if code, _ := f.status("POST", "/start", nil); code != 409 {
		t.Fatalf("start without a network: %d", code)
	}
	if code, _ := f.status("POST", "/init", map[string]any{"name": " "}); code != 400 {
		t.Fatalf("empty name: %d", code)
	}
	made := f.ok("POST", "/init", map[string]any{"name": "box"})
	secret, _ := made["secret"].(string)
	if !strings.HasPrefix(secret, "imece-secret") {
		t.Fatalf("init gave %v", made)
	}
	if code, _ := f.status("POST", "/init", map[string]any{"name": "box"}); code != 409 {
		t.Fatalf("second init: %d", code)
	}

	// the state never holds the secret
	_, _, raw := f.do("GET", "/state", f.s.token, "", nil)
	if strings.Contains(raw, secret) {
		t.Fatalf("the state shows the secret: %s", raw)
	}
	if got := f.ok("GET", "/secret", nil)["secret"]; got != secret {
		t.Fatalf("secret: %v", got)
	}

	st = f.ok("POST", "/start", nil)
	if st["running"] != true || st["dashboard"] != true {
		t.Fatalf("after start: %v", st)
	}
	if code, _ := f.status("POST", "/start", nil); code != 409 {
		t.Fatalf("second start: %d", code)
	}
	if code, _ := f.status("POST", "/secret/new", nil); code != 409 {
		t.Fatalf("new secret while running: %d", code)
	}
	if code, _ := f.status("POST", "/secret/set", map[string]any{"secret": secret}); code != 409 {
		t.Fatalf("set secret while running: %d", code)
	}

	st = f.ok("POST", "/stop", nil)
	if st["running"] != false {
		t.Fatalf("after stop: %v", st)
	}
	fresh := f.ok("POST", "/secret/new", nil)["secret"]
	if fresh == secret || fresh == "" {
		t.Fatalf("new secret: %v", fresh)
	}
	if got := f.ok("GET", "/secret", nil)["secret"]; got != fresh {
		t.Fatalf("the new secret was not kept: %v", got)
	}
}

func TestJoin(t *testing.T) {
	f := newFixture(t, nil)
	if code, msg := f.status("POST", "/join", map[string]any{"name": "box", "secret": "nonsense"}); code != 400 || !strings.Contains(msg, "not a network secret") {
		t.Fatalf("bad secret: %d %q", code, msg)
	}
	other := t.TempDir()
	secret, err := node.Init(filepath.Join(other, "a"), node.Setup{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	got := f.ok("POST", "/join", map[string]any{"name": "box", "secret": "  " + secret.String() + "\n"})
	if got["network"] != secret.NetworkID() {
		t.Fatalf("joined %v", got)
	}
	st := f.ok("GET", "/state", nil)
	if st["configured"] != true || st["network"] != secret.NetworkID() {
		t.Fatalf("state: %v", st)
	}
	if code, _ := f.status("POST", "/join", map[string]any{"name": "box", "secret": secret.String()}); code != 409 {
		t.Fatalf("second join: %d", code)
	}
}

func TestSwitchSecret(t *testing.T) {
	f := newFixture(t, nil)
	f.ok("POST", "/init", map[string]any{"name": "box"})
	other, err := node.Init(filepath.Join(t.TempDir(), "o"), node.Setup{Name: "o"})
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := f.status("POST", "/secret/set", map[string]any{"secret": "junk"}); code != 400 {
		t.Fatalf("junk: %d", code)
	}
	f.ok("POST", "/secret/set", map[string]any{"secret": other.String()})
	if got := f.ok("GET", "/secret", nil)["secret"]; got != other.String() {
		t.Fatalf("not switched: %v", got)
	}
}

func TestAFailingNodeIsReported(t *testing.T) {
	f := newFixture(t, errors.New("port in use"))
	f.ok("POST", "/init", map[string]any{"name": "box"})
	if code, msg := f.status("POST", "/start", nil); code != 500 || !strings.Contains(msg, "port in use") {
		t.Fatalf("failed start: %d %q", code, msg)
	}
	st := f.ok("GET", "/state", nil)
	if st["running"] != false || st["last_error"] != "port in use" {
		t.Fatalf("state after the failure: %v", st)
	}
}

func TestAnotherProcessRunsTheNode(t *testing.T) {
	f := newFixture(t, nil)
	f.ok("POST", "/init", map[string]any{"name": "box"})
	unlock, err := node.Lock(f.dir) // what a running `imece node` holds
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if st := f.ok("GET", "/state", nil); st["elsewhere"] != true || st["running"] != false {
		t.Fatalf("state: %v", st)
	}
	if code, _ := f.status("POST", "/start", nil); code != 409 {
		t.Fatalf("start over another process: %d", code)
	}
	if code, _ := f.status("POST", "/secret/new", nil); code != 409 {
		t.Fatalf("new secret under another process: %d", code)
	}
}

// A node that crashed or was killed leaves its local.json, but not its lock:
// the node does not run, and it can start again.
func TestALocalJSONLeftByACrashDoesNotRun(t *testing.T) {
	f := newFixture(t, nil)
	f.ok("POST", "/init", map[string]any{"name": "box"})
	if err := writeLocal(filepath.Join(f.dir, localapi.FileName)); err != nil {
		t.Fatal(err)
	}
	if st := f.ok("GET", "/state", nil); st["elsewhere"] != false || st["running"] != false {
		t.Fatalf("state: %v", st)
	}
	f.ok("POST", "/secret/new", nil)
	if st := f.ok("POST", "/start", nil); st["running"] != true {
		t.Fatalf("start over a stale local.json: %v", st)
	}
}

func TestThePageIsServedWithoutAToken(t *testing.T) {
	f := newFixture(t, nil)
	resp, err := f.cl.Get("http://" + f.s.ln.Addr().String() + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("page: %d %v", resp.StatusCode, resp.Header)
	}
}

func TestASecondLauncherFindsTheFirst(t *testing.T) {
	f := newFixture(t, nil)
	url, ok := Running(f.dir)
	if !ok || url != f.s.URL() {
		t.Fatalf("running: %q %v, want %q", url, ok, f.s.URL())
	}
	if st, err := os.Stat(filepath.Join(f.dir, FileName)); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("launcher.json: %v %v", st, err)
	}
}

func TestAStaleLauncherFileIsIgnored(t *testing.T) {
	dir := t.TempDir()
	raw, _ := json.Marshal(Info{Addr: "127.0.0.1:1", Token: "dead"})
	if err := os.WriteFile(filepath.Join(dir, FileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if url, ok := Running(dir); ok {
		t.Fatalf("a dead launcher answered: %q", url)
	}
}

func TestServeEndsWithItsContextAndRemovesTheFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "node")
	s, err := New(Options{Dir: dir, DefName: "box", Run: fakeRun(dir, nil)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx) }()
	f := &fixture{t: t, s: s, dir: dir, cl: &http.Client{}}
	f.ok("POST", "/init", map[string]any{"name": "box"})
	f.ok("POST", "/start", nil)
	if code, _, _ := f.do("POST", "/quit", s.token, "", nil); code == 200 {
		t.Fatal("there is no quit endpoint any more")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not end")
	}
	if _, err := os.Stat(filepath.Join(dir, FileName)); err == nil {
		t.Fatal("launcher.json is still there")
	}
	if _, err := os.Stat(filepath.Join(dir, localapi.FileName)); err == nil {
		t.Fatal("the node was left running")
	}
}

func TestDeleteTheNode(t *testing.T) {
	f := newFixture(t, nil)
	if code, _ := f.status("POST", "/delete", map[string]any{"network": "x"}); code != 409 {
		t.Fatalf("delete with no node: %d", code)
	}
	made := f.ok("POST", "/init", map[string]any{"name": "box"})
	network := made["network"].(string)
	// tokens and a file of the node
	if err := os.WriteFile(filepath.Join(f.dir, MCPTokenFile), []byte("t\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "extra.file"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _ := f.status("POST", "/delete", map[string]any{"network": "wrong"}); code != 400 {
		t.Fatalf("delete with another network id: %d", code)
	}
	if code, _ := f.status("POST", "/delete", nil); code != 400 {
		t.Fatalf("delete with no network id: %d", code)
	}
	f.ok("POST", "/start", nil)
	if code, _ := f.status("POST", "/delete", map[string]any{"network": network}); code != 409 {
		t.Fatalf("delete while it runs: %d", code)
	}
	f.ok("POST", "/stop", nil)
	if code, _, _ := f.do("POST", "/delete", "", "", map[string]any{"network": network}); code != 401 {
		t.Fatalf("delete with no token: %d", code)
	}
	st := f.ok("POST", "/delete", map[string]any{"network": network})
	if st["configured"] != false {
		t.Fatalf("after delete: %v", st)
	}
	for _, gone := range []string{"network.secret", "extra.file"} {
		if _, err := os.Stat(filepath.Join(f.dir, gone)); err == nil {
			t.Errorf("%s is still there", gone)
		}
	}
	for _, kept := range []string{FileName, MCPTokenFile} {
		if _, err := os.Stat(filepath.Join(f.dir, kept)); err != nil {
			t.Errorf("%s was removed: %v", kept, err)
		}
	}
	// the machine can make a node again
	f.ok("POST", "/init", map[string]any{"name": "again"})
}

func TestAutostartRunsAConfiguredNode(t *testing.T) {
	f := newFixture(t, nil)
	f.s.Autostart() // no network yet: nothing happens
	if f.ok("GET", "/state", nil)["running"] != false {
		t.Fatal("started without a network")
	}
	f.ok("POST", "/init", map[string]any{"name": "box"})
	f.s.Autostart()
	deadline := time.Now().Add(5 * time.Second)
	for f.ok("GET", "/state", nil)["running"] != true {
		if time.Now().After(deadline) {
			t.Fatal("the node did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTheNodesAPIIsServedUnderTheLaunchersToken(t *testing.T) {
	f := newFixture(t, nil)
	// no node yet
	if code, msg := f.status("GET", "/../local/v1/status", nil); code == 200 {
		t.Fatalf("a path outside the launcher API answered 200 (%s)", msg)
	}
	get := func(token, host string) int {
		req, _ := http.NewRequest("GET", "http://"+f.s.ln.Addr().String()+"/local/v1/status", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if host != "" {
			req.Host = host
		}
		resp, err := f.cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if code := get(f.s.token, ""); code != 409 {
		t.Fatalf("before a node runs: %d", code)
	}
	f.ok("POST", "/init", map[string]any{"name": "box"})
	f.ok("POST", "/start", nil)
	if code := get(f.s.token, ""); code != 200 {
		t.Fatalf("with the launcher's token: %d", code)
	}
	if code := get("", ""); code != 401 {
		t.Fatalf("without a token: %d", code)
	}
	if code := get("wrong", ""); code != 401 {
		t.Fatalf("with a wrong token: %d", code)
	}
	if code := get(f.s.token, "evil.example:1"); code != 403 {
		t.Fatalf("with a rebound host: %d", code)
	}
	// a body bigger than the launcher's own 64 KB cap still reaches the node's API
	big := strings.NewReader(strings.Repeat("x", 200<<10))
	req, _ := http.NewRequest("POST", "http://"+f.s.ln.Addr().String()+"/local/v1/tasks", big)
	req.Header.Set("Authorization", "Bearer "+f.s.token)
	resp, err := f.cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("a large body: %d", resp.StatusCode)
	}
	f.ok("POST", "/stop", nil)
	if code := get(f.s.token, ""); code != 409 {
		t.Fatalf("after the node stopped: %d", code)
	}
}

func TestTheDashboardPageIsServedWithoutAToken(t *testing.T) {
	f := newFixture(t, nil)
	for _, p := range []string{"/base.css", "/dashboard", "/dashboard.js", "/dashboard.css", "/agent", "/agent.js", "/agent.css"} {
		req, _ := http.NewRequest("GET", "http://"+f.s.ln.Addr().String()+p, nil)
		resp, err := f.cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		_, _ = b.ReadFrom(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || b.Len() == 0 || strings.Contains(b.String(), f.s.token) {
			t.Fatalf("%s: %d", p, resp.StatusCode)
		}
	}
}

func TestThePortIsTriedFirstAndAFreeOneUsedWhenTaken(t *testing.T) {
	hold, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	taken := hold.Addr().(*net.TCPAddr).Port
	dir := t.TempDir()
	s, err := New(Options{Dir: dir, Port: taken, Run: fakeRun(dir, nil)})
	if err != nil {
		t.Fatal(err)
	}
	defer s.ln.Close()
	if got := s.ln.Addr().(*net.TCPAddr).Port; got == taken || got == 0 {
		t.Fatalf("a taken port gave %d", got)
	}
	hold.Close()
	s2, err := New(Options{Dir: t.TempDir(), Port: taken, Run: fakeRun(dir, nil)})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.ln.Close()
	if got := s2.ln.Addr().(*net.TCPAddr).Port; got != taken {
		t.Fatalf("a free port %d gave %d", taken, got)
	}
}

func TestMCPNeedsItsOwnToken(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "node")
	mcpH := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"ok": "yes"}) })
	s, err := New(Options{Dir: dir, MCP: mcpH, Run: fakeRun(dir, nil)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = s.Serve(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	tok, err := MCPToken(dir)
	if err != nil || tok == "" || tok == s.token {
		t.Fatalf("mcp token %q %v (launcher %q)", tok, err, s.token)
	}
	if again, _ := MCPToken(dir); again != tok {
		t.Fatalf("the token changed: %q then %q", tok, again)
	}
	if st, err := os.Stat(filepath.Join(dir, MCPTokenFile)); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("token file: %v %v", st, err)
	}
	call := func(method, path, bearer, origin, host string) int {
		req, _ := http.NewRequest(method, "http://"+s.ln.Addr().String()+path, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if host != "" {
			req.Host = host
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	addr := s.ln.Addr().String()
	for _, c := range []struct {
		name                         string
		method, path, bearer, origin string
		host                         string
		want                         int
	}{
		{"mcp token", "POST", "/mcp", tok, "", "", 200},
		{"mcp token, own origin", "POST", "/mcp", tok, "http://" + addr, "", 200},
		{"no token", "POST", "/mcp", "", "", "", 401},
		{"launcher token on /mcp", "POST", "/mcp", s.token, "", "", 401},
		{"foreign origin", "POST", "/mcp", tok, "http://evil.example", "", 403},
		{"rebound host", "POST", "/mcp", tok, "", "evil.example:1", 403},
		{"mcp token on the launcher api", "GET", Prefix + "/state", tok, "", "", 401},
		{"mcp token on the secret", "GET", Prefix + "/secret", tok, "", "", 401},
		{"mcp token on the node api", "GET", "/local/v1/status", tok, "", "", 401},
	} {
		if got := call(c.method, c.path, c.bearer, c.origin, c.host); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

func TestNoMCPEndpointWithoutAHandler(t *testing.T) {
	f := newFixture(t, nil)
	req, _ := http.NewRequest("POST", "http://"+f.s.ln.Addr().String()+"/mcp", nil)
	resp, err := f.cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("/mcp with no handler: %d", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(f.dir, MCPTokenFile)); err == nil {
		t.Fatal("a token was made for no endpoint")
	}
}
