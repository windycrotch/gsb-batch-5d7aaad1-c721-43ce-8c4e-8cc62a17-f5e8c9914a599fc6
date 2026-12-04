// gateway: SPIKE prototype of the GHA-006 registry gateway. Not production code.
//
// One HTTP listener serves every upstream registry for every runner:
//
//	/v2/r/<runner-token>/<registry>/<repo...>/manifests/<ref>
//	/v2/r/<runner-token>/<registry>/<repo...>/blobs/<digest>
//
// Docker/containerd/BuildKit reach it through hosts.toml / buildkitd.toml
// mirror entries with that path prefix (override_path). The registry comes from
// the path (written by gha-scaleset), never guessed.
//
// Auth model (per request, per runner):
//   - credentials: whatever the runner's credential helper relayed for that
//     registry (POST /_gw/creds), else anonymous.
//   - manifests: always resolved upstream with the runner's credentials (HEAD
//     for tags, cheap on Docker Hub limits); upstream 401/403/404 is returned
//     as-is. On success the runner is granted the manifest digest and, once the
//     body is known, every blob/child manifest it references.
//   - blobs: served from cache only if granted to that runner; otherwise
//     fetched upstream with the runner's credentials (which proves access),
//     streamed and stored.
//
// Control API (spike: on the same listener, unauthenticated runner
// registration is replaced by a static admin token):
//
//	POST /_gw/runners           {"token": "..."}            (admin)
//	DELETE /_gw/runners/<token>                             (admin)
//	POST /_gw/creds             {"registry","username","secret"} (X-Runner-Token)
//	DELETE /_gw/creds/<registry>                            (X-Runner-Token)
//	GET /_gw/stats                                          (admin)
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

type creds struct{ user, secret string }

type runnerState struct {
	creds   map[string]creds               // registry -> creds
	granted map[string]map[string]struct{} // registry/repo -> digests
}

type gw struct {
	dir      string
	admin    string
	insecure map[string]bool // registries reached over plain http (spike: test registry)
	log      *slog.Logger

	mu      sync.Mutex
	runners map[string]*runnerState

	hits, misses, denied, upstreamHEAD, upstreamGET atomic.Int64
}

var (
	reManifest = regexp.MustCompile(`^/v2/r/([^/]+)/([^/]+)/(.+)/manifests/([^/]+)$`)
	reBlob     = regexp.MustCompile(`^/v2/r/([^/]+)/([^/]+)/(.+)/blobs/(sha256:[a-f0-9]{64})$`)
	reBase     = regexp.MustCompile(`^/v2/(r/[^/]+/[^/]+/?)?$`)
)

const manifestAccept = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

func main() {
	addr := flag.String("listen", "127.0.0.1:5500", "listen address")
	dir := flag.String("dir", "/var/lib/gha-gateway", "cache directory")
	insecure := flag.String("insecure", "", "comma-separated registries to reach over http (tests)")
	flag.Parse()
	admin := os.Getenv("GW_ADMIN_TOKEN")
	if admin == "" {
		fmt.Fprintln(os.Stderr, "GW_ADMIN_TOKEN required")
		os.Exit(2)
	}
	g := &gw{dir: *dir, admin: admin, insecure: map[string]bool{}, runners: map[string]*runnerState{},
		log: slog.New(slog.NewTextHandler(os.Stdout, nil))}
	for _, r := range strings.Split(*insecure, ",") {
		if r != "" {
			g.insecure[r] = true
		}
	}
	for _, d := range []string{"blobs", "manifests", "tmp"} {
		_ = os.MkdirAll(filepath.Join(g.dir, d), 0o700)
	}
	g.log.Info("gateway listening", "addr", *addr, "dir", *dir)
	srv := &http.Server{Addr: *addr, Handler: g, ReadHeaderTimeout: 10 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		g.log.Error("serve", "err", err)
		os.Exit(1)
	}
}

func (g *gw) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case strings.HasPrefix(p, "/_gw/"):
		g.control(w, r)
	case reBase.MatchString(p):
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		w.WriteHeader(http.StatusOK)
	case reManifest.MatchString(p):
		m := reManifest.FindStringSubmatch(p)
		g.manifest(w, r, m[1], m[2], m[3], m[4])
	case reBlob.MatchString(p):
		m := reBlob.FindStringSubmatch(p)
		g.blob(w, r, m[1], m[2], m[3], m[4])
	default:
		g.log.Info("unhandled", "method", r.Method, "path", redact(p))
		http.NotFound(w, r)
	}
}

// redact hides runner tokens in logs.
func redact(p string) string {
	if strings.HasPrefix(p, "/v2/r/") {
		parts := strings.SplitN(p, "/", 5)
		if len(parts) >= 4 {
			parts[3] = "<runner>"
		}
		return strings.Join(parts, "/")
	}
	return p
}

func (g *gw) runner(tok string) *runnerState {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.runners[tok]
}

func (g *gw) control(w http.ResponseWriter, r *http.Request) {
	isAdmin := r.Header.Get("Authorization") == "Bearer "+g.admin
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/_gw/runners" && isAdmin:
		var b struct{ Token string }
		if json.NewDecoder(r.Body).Decode(&b) != nil || b.Token == "" {
			http.Error(w, "bad body", 400)
			return
		}
		g.mu.Lock()
		g.runners[b.Token] = &runnerState{creds: map[string]creds{}, granted: map[string]map[string]struct{}{}}
		g.mu.Unlock()
		w.WriteHeader(204)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/_gw/runners/") && isAdmin:
		g.mu.Lock()
		delete(g.runners, strings.TrimPrefix(r.URL.Path, "/_gw/runners/"))
		g.mu.Unlock()
		w.WriteHeader(204)
	case r.Method == http.MethodPost && r.URL.Path == "/_gw/creds":
		rs := g.runner(r.Header.Get("X-Runner-Token"))
		var b struct{ Registry, Username, Secret string }
		if rs == nil || json.NewDecoder(r.Body).Decode(&b) != nil || b.Registry == "" {
			http.Error(w, "forbidden", 403)
			return
		}
		reg := normRegistry(b.Registry)
		g.mu.Lock()
		rs.creds[reg] = creds{b.Username, b.Secret}
		g.mu.Unlock()
		g.log.Info("credentials relayed", "registry", reg, "user", b.Username)
		w.WriteHeader(204)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/_gw/creds/"):
		rs := g.runner(r.Header.Get("X-Runner-Token"))
		if rs == nil {
			http.Error(w, "forbidden", 403)
			return
		}
		g.mu.Lock()
		delete(rs.creds, normRegistry(strings.TrimPrefix(r.URL.Path, "/_gw/creds/")))
		g.mu.Unlock()
		w.WriteHeader(204)
	case r.Method == http.MethodGet && r.URL.Path == "/_gw/stats" && isAdmin:
		g.mu.Lock()
		n := len(g.runners)
		g.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]int64{"runners": int64(n), "blobHits": g.hits.Load(), "blobMisses": g.misses.Load(),
			"denied": g.denied.Load(), "upstreamHEAD": g.upstreamHEAD.Load(), "upstreamGET": g.upstreamGET.Load()})
	default:
		http.Error(w, "forbidden", 403)
	}
}

// normRegistry maps credential-helper server URLs to registry hosts.
func normRegistry(s string) string {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
	s = strings.SplitN(s, "/", 2)[0]
	switch s {
	case "index.docker.io", "registry-1.docker.io", "docker.io":
		return "docker.io"
	}
	return s
}

func (g *gw) authFor(rs *runnerState, reg string) authn.Authenticator {
	g.mu.Lock()
	c, ok := rs.creds[reg]
	g.mu.Unlock()
	if !ok {
		return authn.Anonymous
	}
	return &authn.Basic{Username: c.user, Password: c.secret}
}

func (g *gw) ref(reg, repo string) (name.Repository, error) {
	opts := []name.Option{name.StrictValidation}
	if g.insecure[reg] {
		opts = append(opts, name.Insecure)
	}
	return name.NewRepository(reg+"/"+repo, opts...)
}

func (g *gw) grant(rs *runnerState, reg, repo string, digests ...string) {
	k := reg + "/" + repo
	g.mu.Lock()
	defer g.mu.Unlock()
	if rs.granted[k] == nil {
		rs.granted[k] = map[string]struct{}{}
	}
	for _, d := range digests {
		rs.granted[k][d] = struct{}{}
	}
}

func (g *gw) isGranted(rs *runnerState, reg, repo, d string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := rs.granted[reg+"/"+repo][d]
	return ok
}

func upstreamStatus(err error) int {
	var te *transport.Error
	if errors.As(err, &te) && te.StatusCode != 0 {
		return te.StatusCode
	}
	return http.StatusBadGateway
}

func (g *gw) manifest(w http.ResponseWriter, r *http.Request, tok, reg, repo, ref string) {
	rs := g.runner(tok)
	if rs == nil {
		g.denied.Add(1)
		http.Error(w, "unknown runner", http.StatusUnauthorized)
		return
	}
	repoRef, err := g.ref(reg, repo)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	auth := g.authFor(rs, reg)
	var mref name.Reference
	if strings.HasPrefix(ref, "sha256:") {
		mref = repoRef.Digest(ref)
	} else {
		mref = repoRef.Tag(ref)
	}
	// 1. Resolve with the runner's own credentials (HEAD): proves access, gives
	//    the current digest. Upstream decides; we never answer from cache alone.
	g.upstreamHEAD.Add(1)
	desc, err := remote.Head(mref, remote.WithAuth(auth), remote.WithContext(ctx))
	if err != nil {
		code := upstreamStatus(err)
		g.denied.Add(1)
		g.log.Info("manifest refused by upstream", "registry", reg, "repo", repo, "ref", ref, "status", code)
		http.Error(w, http.StatusText(code), code)
		return
	}
	dg := desc.Digest.String()
	g.grant(rs, reg, repo, dg)
	body, mt, cached := g.cachedManifest(dg)
	if !cached {
		g.upstreamGET.Add(1)
		d, err := remote.Get(repoRef.Digest(dg), remote.WithAuth(auth), remote.WithContext(ctx))
		if err != nil {
			code := upstreamStatus(err)
			http.Error(w, http.StatusText(code), code)
			return
		}
		body, mt = d.Manifest, string(d.MediaType)
		g.storeManifest(dg, mt, body)
	}
	// 2. Grant everything this manifest references to this runner.
	g.grant(rs, reg, repo, children(body)...)
	w.Header().Set("Content-Type", mt)
	w.Header().Set("Docker-Content-Digest", dg)
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
	g.log.Info("manifest", "registry", reg, "repo", repo, "ref", ref, "digest", dg[:19], "fromCache", cached)
}

// children lists digests referenced by a manifest or index (config, layers,
// child manifests), so that a runner that proved access to the parent can get them.
func children(body []byte) []string {
	var m struct {
		Config    struct{ Digest string }
		Layers    []struct{ Digest string }
		Manifests []struct{ Digest string }
	}
	if json.Unmarshal(body, &m) != nil {
		return nil
	}
	var out []string
	if m.Config.Digest != "" {
		out = append(out, m.Config.Digest)
	}
	for _, l := range m.Layers {
		out = append(out, l.Digest)
	}
	for _, c := range m.Manifests {
		out = append(out, c.Digest)
	}
	return out
}

func (g *gw) blob(w http.ResponseWriter, r *http.Request, tok, reg, repo, dg string) {
	rs := g.runner(tok)
	if rs == nil {
		g.denied.Add(1)
		http.Error(w, "unknown runner", http.StatusUnauthorized)
		return
	}
	path := filepath.Join(g.dir, "blobs", strings.TrimPrefix(dg, "sha256:"))
	if g.isGranted(rs, reg, repo, dg) {
		if f, err := os.Open(path); err == nil {
			defer f.Close()
			st, _ := f.Stat()
			g.hits.Add(1)
			w.Header().Set("Docker-Content-Digest", dg)
			w.Header().Set("Content-Length", fmt.Sprint(st.Size()))
			w.Header().Set("Content-Type", "application/octet-stream")
			if r.Method != http.MethodHead {
				_, _ = io.Copy(w, f)
			}
			return
		}
	}
	// Not granted, or not cached: fetch upstream with THIS runner's
	// credentials. Upstream's answer is the authorization decision.
	repoRef, err := g.ref(reg, repo)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()
	l, err := remote.Layer(repoRef.Digest(dg), remote.WithAuth(g.authFor(rs, reg)), remote.WithContext(ctx))
	if err == nil {
		var rc io.ReadCloser
		if rc, err = l.Compressed(); err == nil {
			defer rc.Close()
			g.misses.Add(1)
			g.upstreamGET.Add(1)
			g.grant(rs, reg, repo, dg)
			g.streamAndStore(w, r, rc, dg, path)
			return
		}
	}
	code := upstreamStatus(err)
	g.denied.Add(1)
	g.log.Info("blob refused by upstream", "registry", reg, "repo", repo, "digest", dg[:19], "status", code)
	http.Error(w, http.StatusText(code), code)
}

// streamAndStore sends the blob to the client and writes it to the cache,
// keeping it only if the content hash matches.
func (g *gw) streamAndStore(w http.ResponseWriter, r *http.Request, rc io.Reader, dg, path string) {
	tmp, err := os.CreateTemp(filepath.Join(g.dir, "tmp"), "blob-")
	if err != nil {
		http.Error(w, "cache", 500)
		return
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	w.Header().Set("Docker-Content-Digest", dg)
	w.Header().Set("Content-Type", "application/octet-stream")
	var dst io.Writer = io.MultiWriter(tmp, h)
	if r.Method != http.MethodHead {
		dst = io.MultiWriter(tmp, h, w)
	}
	if _, err := io.Copy(dst, rc); err != nil {
		tmp.Close()
		return
	}
	tmp.Close()
	if "sha256:"+hex.EncodeToString(h.Sum(nil)) != dg {
		g.log.Warn("digest mismatch, not cached", "digest", dg[:19])
		return
	}
	_ = os.Rename(tmp.Name(), path)
}

func (g *gw) cachedManifest(dg string) ([]byte, string, bool) {
	base := filepath.Join(g.dir, "manifests", strings.TrimPrefix(dg, "sha256:"))
	body, err1 := os.ReadFile(base)
	mt, err2 := os.ReadFile(base + ".type")
	if err1 != nil || err2 != nil {
		return nil, "", false
	}
	sum := sha256.Sum256(body)
	if "sha256:"+hex.EncodeToString(sum[:]) != dg {
		return nil, "", false
	}
	return body, string(bytes.TrimSpace(mt)), true
}

func (g *gw) storeManifest(dg, mt string, body []byte) {
	base := filepath.Join(g.dir, "manifests", strings.TrimPrefix(dg, "sha256:"))
	_ = os.WriteFile(base+".type", []byte(mt), 0o600)
	_ = os.WriteFile(base, body, 0o600)
}
