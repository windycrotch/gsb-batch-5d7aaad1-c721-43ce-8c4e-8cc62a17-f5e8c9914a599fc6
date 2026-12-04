package git

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// Integration tests against real git: the repository is built with the git
// CLI; HTTPS goes through `git http-backend` (CGI), SSH through
// `git-upload-pack` behind an in-process SSH server. Skipped without git.

func needGit(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	return p
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// makeRepo builds a bare repo with history (so the pack has deltas), a
// nested path, a branch and an annotated tag. Returns the bare path and the
// expected contents per ref.
func makeRepo(t *testing.T, objectFormat string) (bare string, want map[string]string) {
	t.Helper()
	root := t.TempDir()
	work := filepath.Join(root, "work")
	bare = filepath.Join(root, "repo.git")
	args := []string{"init", "-q", "-b", "main"}
	if objectFormat != "" {
		args = append(args, "--object-format="+objectFormat)
	}
	gitIn(t, root, append(args, work)...)
	big := strings.Repeat("line of config that makes deltas worthwhile\n", 400)
	want = map[string]string{}
	for i := 1; i <= 5; i++ {
		_ = os.MkdirAll(filepath.Join(work, "hosts", "bbb"), 0o755)
		body := fmt.Sprintf("maxRunners: %d\n# %s", i, big)
		_ = os.WriteFile(filepath.Join(work, "hosts", "bbb", "gha.yaml"), []byte(body), 0o644)
		_ = os.WriteFile(filepath.Join(work, "other.txt"), []byte(fmt.Sprint(i)), 0o644)
		gitIn(t, work, "add", "-A")
		gitIn(t, work, "commit", "-q", "-m", fmt.Sprint("c", i))
		if i == 3 {
			gitIn(t, work, "tag", "-a", "v3", "-m", "tag v3")
			want["v3"] = body
		}
	}
	want["main"] = fmt.Sprintf("maxRunners: 5\n# %s", big)
	want[""] = want["main"]
	gitIn(t, work, "checkout", "-q", "-b", "feature")
	fb := "maxRunners: 99\n"
	_ = os.WriteFile(filepath.Join(work, "hosts", "bbb", "gha.yaml"), []byte(fb), 0o644)
	gitIn(t, work, "commit", "-q", "-am", "feature")
	want["feature"] = fb
	gitIn(t, work, "checkout", "-q", "main")
	gitIn(t, root, "clone", "-q", "--bare", work, bare)
	gitIn(t, bare, "config", "uploadpack.allowFilter", "true")
	gitIn(t, bare, "config", "uploadpack.allowAnySHA1InWant", "true")
	gitIn(t, bare, "repack", "-adq") // deltas
	return bare, want
}

// httpServer serves bare via git http-backend, requiring basic auth.
func httpServer(t *testing.T, bare, user, pass string) string {
	t.Helper()
	gitPath := needGit(t)
	backend := &cgi.Handler{
		Path: gitPath,
		Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + filepath.Dir(bare), "GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null"},
		InheritEnv: []string{"PATH"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != user || p != pass {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		r.Header.Set("Git-Protocol", r.Header.Get("Git-Protocol")) // passed to CGI as HTTP_GIT_PROTOCOL
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/" + filepath.Base(bare)
}

func TestHTTPFetchRefs(t *testing.T) {
	needGit(t)
	for _, format := range []string{"", "sha256"} {
		t.Run("format="+format, func(t *testing.T) {
			bare, want := makeRepo(t, format)
			url := httpServer(t, bare, "x-access-token", "tok-123")
			for ref, body := range want {
				s := &Source{URL: url, Ref: ref, Path: "hosts/bbb/gha.yaml", Secret: "tok-123"}
				got, commit, err := s.Fetch(context.Background())
				if err != nil {
					t.Fatalf("ref %q: %v", ref, err)
				}
				if string(got) != body || len(commit) < 40 {
					t.Fatalf("ref %q: wrong content (%d bytes, commit %q)", ref, len(got), commit)
				}
			}
		})
	}
}

func TestHTTPErrors(t *testing.T) {
	needGit(t)
	bare, _ := makeRepo(t, "")
	url := httpServer(t, bare, "x-access-token", "tok-123")
	ctx := context.Background()
	cases := []struct {
		name string
		src  Source
		want string
	}{
		{"bad token", Source{URL: url, Path: "hosts/bbb/gha.yaml", Secret: "wrong-token-zz"}, "authentication failed"},
		{"missing ref", Source{URL: url, Ref: "nope", Path: "hosts/bbb/gha.yaml", Secret: "tok-123"}, `ref "nope" not found`},
		{"missing file", Source{URL: url, Path: "hosts/bbb/none.yaml", Secret: "tok-123"}, "not found"},
		{"missing dir", Source{URL: url, Path: "nodir/x.yaml", Secret: "tok-123"}, `"nodir" not found`},
		{"path is a dir", Source{URL: url, Path: "hosts/bbb", Secret: "tok-123"}, "not a regular file"},
		{"file as dir", Source{URL: url, Path: "other.txt/x", Secret: "tok-123"}, "not a directory"},
		{"missing repo", Source{URL: strings.TrimSuffix(url, "repo.git") + "nope.git", Path: "x", Secret: "tok-123"}, "not found"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := c.src.Fetch(ctx)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if strings.Contains(err.Error(), "tok-123") || strings.Contains(err.Error(), "wrong-token-zz") {
				t.Fatalf("secret in error: %v", err)
			}
		})
	}
}

// A server without filter support is refused with a clear error.
func TestHTTPNoFilter(t *testing.T) {
	needGit(t)
	bare, _ := makeRepo(t, "")
	gitIn(t, bare, "config", "uploadpack.allowFilter", "false")
	url := httpServer(t, bare, "u", "p")
	_, _, err := (&Source{URL: url, Path: "other.txt", Identity: "u", Secret: "p"}).Fetch(context.Background())
	if err == nil || !strings.Contains(err.Error(), "filter") {
		t.Fatalf("got %v", err)
	}
}

// --- SSH ---------------------------------------------------------------------

type sshFixture struct {
	url, knownHosts, clientKey, otherKey string
}

func sshServer(t *testing.T, bare string) sshFixture {
	t.Helper()
	gitPath := needGit(t)
	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, _ := ssh.NewSignerFromKey(hostPriv)
	clientPub, clientPriv, _ := ed25519.GenerateKey(rand.Reader)
	authorized, _ := ssh.NewPublicKey(clientPub)
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if string(k.Marshal()) == string(authorized.Marshal()) {
			return nil, nil
		}
		return nil, fmt.Errorf("denied")
	}}
	cfg.AddHostKey(hostSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveSSH(c, cfg, gitPath, filepath.Dir(bare))
		}
	}()
	dir := t.TempDir()
	kh := filepath.Join(dir, "known_hosts")
	addr := ln.Addr().String()
	host, port, _ := net.SplitHostPort(addr)
	_ = os.WriteFile(kh, []byte(fmt.Sprintf("[%s]:%s %s", host, port, ssh.MarshalAuthorizedKey(hostSigner.PublicKey()))), 0o600)
	return sshFixture{
		url:        "ssh://git@" + addr + "/" + filepath.Base(bare),
		knownHosts: kh,
		clientKey:  pemKey(t, clientPriv),
		otherKey:   pemKey(t, nil),
	}
}

func pemKey(t *testing.T, k ed25519.PrivateKey) string {
	t.Helper()
	if k == nil {
		_, k, _ = ed25519.GenerateKey(rand.Reader)
	}
	b, err := ssh.MarshalPrivateKey(k, "")
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(b))
}

// serveSSH runs `git upload-pack <root>/<path>` per exec request, passing
// GIT_PROTOCOL from the env request.
func serveSSH(c net.Conn, cfg *ssh.ServerConfig, gitPath, root string) {
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer ch.Close()
			env := []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null"}
			for r := range creqs {
				switch r.Type {
				case "env":
					var kv struct{ K, V string }
					_ = ssh.Unmarshal(r.Payload, &kv)
					if kv.K == "GIT_PROTOCOL" {
						env = append(env, "GIT_PROTOCOL="+kv.V)
					}
					_ = r.Reply(true, nil)
				case "exec":
					var p struct{ Cmd string }
					_ = ssh.Unmarshal(r.Payload, &p)
					_ = r.Reply(true, nil)
					path := strings.Trim(strings.TrimPrefix(p.Cmd, "git-upload-pack "), "'")
					cmd := exec.Command(gitPath, "upload-pack", "--strict", filepath.Join(root, filepath.Base(path)))
					cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, ch, ch, ch.Stderr()
					code := 0
					if err := cmd.Run(); err != nil {
						code = 1
					}
					_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ C uint32 }{uint32(code)}))
					return
				default:
					_ = r.Reply(false, nil)
				}
			}
		}()
	}
}

func TestSSHFetch(t *testing.T) {
	needGit(t)
	bare, want := makeRepo(t, "")
	f := sshServer(t, bare)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, ref := range []string{"", "main", "v3", "feature"} {
		s := &Source{URL: f.url, Ref: ref, Path: "hosts/bbb/gha.yaml", Secret: f.clientKey, KnownHosts: f.knownHosts}
		got, _, err := s.Fetch(ctx)
		if err != nil || string(got) != want[ref] {
			t.Fatalf("ref %q: %v (%d bytes)", ref, err, len(got))
		}
	}
	// scp form, secret from a file
	kf := filepath.Join(t.TempDir(), "id")
	_ = os.WriteFile(kf, []byte(f.clientKey), 0o600)
	addr := strings.TrimPrefix(strings.Split(f.url, "/repo")[0], "ssh://git@")
	host, port, _ := net.SplitHostPort(addr)
	s, err := FromSettings(map[string]any{"url": "ssh://git@" + net.JoinHostPort(host, port) + "/repo.git",
		"path": "other.txt", "secretFile": kf, "knownHosts": f.knownHosts})
	if err != nil {
		t.Fatal(err)
	}
	if got, _, err := s.Fetch(ctx); err != nil || string(got) != "5" {
		t.Fatalf("secretFile: %v %q", err, got)
	}
}

func TestSSHErrors(t *testing.T) {
	needGit(t)
	bare, _ := makeRepo(t, "")
	f := sshServer(t, bare)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	wrongKH := filepath.Join(t.TempDir(), "kh")
	host := strings.Split(strings.TrimPrefix(f.url, "ssh://git@"), "/")[0]
	h, p, _ := net.SplitHostPort(host)
	other, _ := ssh.NewSignerFromKey(mustEd(t))
	_ = os.WriteFile(wrongKH, []byte(fmt.Sprintf("[%s]:%s %s", h, p, ssh.MarshalAuthorizedKey(other.PublicKey()))), 0o600)
	emptyKH := filepath.Join(t.TempDir(), "kh2")
	_ = os.WriteFile(emptyKH, nil, 0o600)
	cases := []struct {
		name string
		src  Source
		want string
	}{
		{"wrong key", Source{URL: f.url, Path: "other.txt", Secret: f.otherKey, KnownHosts: f.knownHosts}, "authentication failed"},
		{"host key mismatch", Source{URL: f.url, Path: "other.txt", Secret: f.clientKey, KnownHosts: wrongKH}, "HOST KEY MISMATCH"},
		{"unknown host", Source{URL: f.url, Path: "other.txt", Secret: f.clientKey, KnownHosts: emptyKH}, "not in knownHosts"},
		{"no knownHosts", Source{URL: f.url, Path: "other.txt", Secret: f.clientKey}, "needs knownHosts"},
		{"no key", Source{URL: f.url, Path: "other.txt", KnownHosts: f.knownHosts}, "needs a private key"},
		{"bad key", Source{URL: f.url, Path: "other.txt", Secret: "not a key", KnownHosts: f.knownHosts}, "cannot parse"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := c.src.Fetch(ctx)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if strings.Contains(err.Error(), "PRIVATE KEY") {
				t.Fatalf("key in error: %v", err)
			}
		})
	}
}

func mustEd(t *testing.T) ed25519.PrivateKey {
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}
