package regcache

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// upstream is a fake registry: an in-process OCI registry behind an optional
// auth front ("basic" or "bearer" with a token endpoint), counting requests.
type upstream struct {
	srv   *httptest.Server
	host  string
	mode  string // "", "basic", "bearer"
	heads atomic.Int64
	gets  atomic.Int64
	blobs atomic.Int64
}

const goodUser, goodPass = "u", "p"

func newUpstream(t *testing.T, mode string) *upstream {
	t.Helper()
	u := &upstream{mode: mode}
	reg := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" { // bearer token endpoint
			user, pass, ok := r.BasicAuth()
			if !ok || user != goodUser || pass != goodPass {
				// anonymous token: valid but grants nothing
				_ = json.NewEncoder(w).Encode(map[string]string{"token": "anon"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"token": "good"})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v2/") && r.URL.Path != "/v2/" {
			switch {
			case strings.Contains(r.URL.Path, "/blobs/"):
				u.blobs.Add(1)
			case r.Method == http.MethodHead:
				u.heads.Add(1)
			default:
				u.gets.Add(1)
			}
		}
		switch u.mode {
		case "basic":
			user, pass, ok := r.BasicAuth()
			if !ok || user != goodUser || pass != goodPass {
				w.Header().Set("WWW-Authenticate", `Basic realm="fake"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		case "bearer":
			if r.Header.Get("Authorization") != "Bearer good" {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="fake"`, srv.URL))
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	u.srv = srv
	u.host = strings.TrimPrefix(srv.URL, "http://")
	return u
}

// push puts a random image into the upstream (bypassing auth via the inner path).
func (u *upstream) push(t *testing.T, repo, tag string) v1.Image {
	t.Helper()
	img, err := random.Image(2048, 3)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := name.ParseReference(u.host+"/"+repo+":"+tag, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	var auth authn.Authenticator = authn.Anonymous
	if u.mode != "" {
		auth = &authn.Basic{Username: goodUser, Password: goodPass}
	}
	if err := remote.Write(ref, img, remote.WithAuth(auth)); err != nil {
		t.Fatal(err)
	}
	u.heads.Store(0)
	u.gets.Store(0)
	u.blobs.Store(0)
	return img
}

type fixture struct {
	gw      *RegistryCache
	runners *Runners
	store   *Store
	srv     *httptest.Server
	up      *upstream
}

func newFixture(t *testing.T, mode string, room func(int64) bool) *fixture {
	t.Helper()
	up := newUpstream(t, mode)
	dir := t.TempDir()
	st, err := OpenStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	tags, err := OpenTags(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	rs := NewRunners()
	gw := New(Options{Registries: []string{up.host}, Insecure: []string{up.host}, Room: room,
		StaleOnError: true, Tags: tags, UpstreamTimeout: 3 * time.Second, CredsGrace: 25 * time.Millisecond}, rs, st)
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)
	return &fixture{gw: gw, runners: rs, store: st, srv: srv, up: up}
}

const tokA, tokB = "runnerAAAAAAAAAAAAAAAAAAAAAAAAAA", "runnerBBBBBBBBBBBBBBBBBBBBBBBBBB"

// pull pulls repo:tag through the registry cache as runner tok, the way containerd
// does with a mirror path: the registry cache is the "registry" and the path carries
// /r/<tok>/<registry>. Returns the image digest or the HTTP status of the
// failure.
func (f *fixture) pull(t *testing.T, tok, repo, tag string) (v1.Hash, int) {
	t.Helper()
	gwHost := strings.TrimPrefix(f.srv.URL, "http://")
	// containerd with override_path sends /v2/r/<tok>/<reg>/<repo>/...; model it
	// with a transport that rewrites /v2/<repo>/... to that path.
	tr := &pathPrefix{base: http.DefaultTransport, prefix: "/v2/r/" + tok + "/" + f.up.host + "/"}
	ref, err := name.ParseReference(gwHost+"/"+repo+":"+tag, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	img, err := remote.Image(ref, remote.WithTransport(tr))
	if err != nil {
		return v1.Hash{}, statusOf(err)
	}
	// force every blob through the registry cache
	layers, err := img.Layers()
	if err != nil {
		return v1.Hash{}, statusOf(err)
	}
	for _, l := range layers {
		rc, err := l.Compressed()
		if err != nil {
			return v1.Hash{}, statusOf(err)
		}
		if _, err := io.Copy(io.Discard, rc); err != nil {
			return v1.Hash{}, statusOf(err)
		}
		rc.Close()
	}
	if _, err := img.RawConfigFile(); err != nil {
		return v1.Hash{}, statusOf(err)
	}
	d, _ := img.Digest()
	return d, 200
}

type pathPrefix struct {
	base   http.RoundTripper
	prefix string
}

func (p *pathPrefix) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasPrefix(r.URL.Path, "/v2/") && r.URL.Path != "/v2/" {
		r = r.Clone(r.Context())
		r.URL.Path = p.prefix + strings.TrimPrefix(r.URL.Path, "/v2/")
	}
	return p.base.RoundTrip(r)
}

func statusOf(err error) int {
	var te *transport.Error
	if errors.As(err, &te) && te.StatusCode != 0 {
		return te.StatusCode
	}
	return -1
}

func (f *fixture) get(t *testing.T, path string) int {
	t.Helper()
	resp, err := http.Get(f.srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// --- tests ------------------------------------------------------------------

// rfc GHA-030: a private manifest denied while anonymous waits briefly for
// relayed credentials (the actions runner logs in and pulls immediately).
func TestPrivateManifestWaitsForRelayedCreds(t *testing.T) {
	f := newFixture(t, "basic", nil)
	f.gw.o.CredsGrace = 500 * time.Millisecond
	f.up.push(t, "lib/app", "1")
	f.runners.Register(tokA)
	go func() {
		time.Sleep(50 * time.Millisecond)
		f.runners.SetCreds(tokA, f.up.host, Creds{Username: goodUser, Secret: goodPass})
	}()
	if _, code := f.pull(t, tokA, "lib/app", "1"); code != 200 {
		t.Fatalf("credentials arriving during the grace window must authorize the pull, got %d", code)
	}
}

func TestPrivateManifestGraceExpires(t *testing.T) {
	f := newFixture(t, "basic", nil)
	f.gw.o.CredsGrace = 50 * time.Millisecond
	f.up.push(t, "lib/app", "1")
	f.runners.Register(tokA)
	if _, code := f.pull(t, tokA, "lib/app", "1"); code != 401 {
		t.Fatalf("no credentials within the grace window: want 401, got %d", code)
	}
}

func TestPublicImageCachedAndSharedAfterOwnCheck(t *testing.T) {
	f := newFixture(t, "", nil)
	img := f.up.push(t, "lib/app", "1")
	want, _ := img.Digest()
	f.runners.Register(tokA)
	f.runners.Register(tokB)
	if d, code := f.pull(t, tokA, "lib/app", "1"); code != 200 || d != want {
		t.Fatalf("A pull: code=%d digest=%v want %v", code, d, want)
	}
	blobsAfterA := f.up.blobs.Load()
	if blobsAfterA == 0 {
		t.Fatal("A should have fetched blobs upstream")
	}
	if d, code := f.pull(t, tokB, "lib/app", "1"); code != 200 || d != want {
		t.Fatalf("B pull: code=%d", code)
	}
	if f.up.blobs.Load() != blobsAfterA {
		t.Fatalf("B's blobs should come from cache: upstream blob requests %d -> %d", blobsAfterA, f.up.blobs.Load())
	}
	if f.up.heads.Load() < 2 {
		t.Fatalf("each runner must do its own upstream manifest check (HEAD), got %d", f.up.heads.Load())
	}
	if f.gw.Stats().BlobHits.Load() == 0 {
		t.Fatal("no cache hits recorded")
	}
}

func testPrivate(t *testing.T, mode string) {
	f := newFixture(t, mode, nil)
	img := f.up.push(t, "team/secret", "1")
	want, _ := img.Digest()
	f.runners.Register(tokA)
	f.runners.Register(tokB)
	f.runners.SetCreds(tokA, f.up.host, Creds{Username: goodUser, Secret: goodPass})
	if d, code := f.pull(t, tokA, "team/secret", "1"); code != 200 || d != want {
		t.Fatalf("A (with creds) pull: code=%d", code)
	}
	if f.store.Count() == 0 {
		t.Fatal("private image not cached")
	}
	// B has no creds: refused by upstream, even though everything is cached.
	if _, code := f.pull(t, tokB, "team/secret", "1"); code != 401 {
		t.Fatalf("B (no creds) must be refused with 401, got %d", code)
	}
	// B asks for a cached blob directly by digest: refused too.
	layers, _ := img.Layers()
	ld, _ := layers[0].Digest()
	path := fmt.Sprintf("/v2/r/%s/%s/team/secret/blobs/%s", tokB, f.up.host, ld)
	if code := f.get(t, path); code != 401 {
		t.Fatalf("cached private blob served to B without proof: %d", code)
	}
	// A again: served from cache after its own upstream check.
	before := f.up.blobs.Load()
	if _, code := f.pull(t, tokA, "team/secret", "1"); code != 200 {
		t.Fatalf("A second pull: %d", code)
	}
	if f.up.blobs.Load() != before {
		t.Fatal("A's second pull should use cached blobs")
	}
	// Credentials removed (docker logout): A is refused like B.
	f.runners.DeleteCreds(tokA, f.up.host)
	if _, code := f.pull(t, tokA, "team/secret", "1"); code != 401 {
		t.Fatalf("after logout A must be refused, got %d", code)
	}
}

func TestPrivateImageBasicAuth(t *testing.T)  { testPrivate(t, "basic") }
func TestPrivateImageBearerAuth(t *testing.T) { testPrivate(t, "bearer") }

func TestUnknownRunnerAndUnservedRegistry(t *testing.T) {
	f := newFixture(t, "", nil)
	f.up.push(t, "lib/app", "1")
	if _, code := f.pull(t, "nobodyNNNNNNNNNNNNNNNNNNNNNNNNNN", "lib/app", "1"); code != 401 {
		t.Fatalf("unknown runner: want 401, got %d", code)
	}
	f.runners.Register(tokA)
	if code := f.get(t, "/v2/r/"+tokA+"/evil.example.com/x/manifests/1"); code != 404 {
		t.Fatalf("registry not in config must not be proxied, got %d", code)
	}
	if code := f.get(t, "/v2/r/"+tokA+"/"+f.up.host+"/UPPER/manifests/1"); code != 400 {
		t.Fatalf("invalid repo name: want 400, got %d", code)
	}
	f.runners.Unregister(tokA)
	if _, code := f.pull(t, tokA, "lib/app", "1"); code != 401 {
		t.Fatalf("unregistered runner: want 401, got %d", code)
	}
}

func TestTagMovesUpstreamNeverStale(t *testing.T) {
	f := newFixture(t, "", nil)
	f.runners.Register(tokA)
	img1 := f.up.push(t, "lib/app", "latest")
	d1, _ := img1.Digest()
	if d, _ := f.pull(t, tokA, "lib/app", "latest"); d != d1 {
		t.Fatal("first pull")
	}
	img2 := f.up.push(t, "lib/app", "latest")
	d2, _ := img2.Digest()
	if d, _ := f.pull(t, tokA, "lib/app", "latest"); d != d2 {
		t.Fatalf("tag moved upstream but the registry cache served %v, want %v", d, d2)
	}
}

func TestPushAndOtherMethodsRefused(t *testing.T) {
	f := newFixture(t, "", nil)
	f.runners.Register(tokA)
	req, _ := http.NewRequest(http.MethodPut, f.srv.URL+"/v2/r/"+tokA+"/"+f.up.host+"/lib/app/manifests/1", strings.NewReader("{}"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("PUT: want 405, got %d", resp.StatusCode)
	}
}

func TestFullCacheStillServes(t *testing.T) {
	f := newFixture(t, "", func(int64) bool { return false }) // no room at all
	img := f.up.push(t, "lib/app", "1")
	want, _ := img.Digest()
	f.runners.Register(tokA)
	if d, code := f.pull(t, tokA, "lib/app", "1"); code != 200 || d != want {
		t.Fatalf("pull with full cache: code=%d", code)
	}
	if f.store.Count() != 0 {
		t.Fatalf("nothing should be stored when full, got %d objects", f.store.Count())
	}
	if f.gw.Stats().NotStored.Load() == 0 {
		t.Fatal("NotStored not counted")
	}
}

func TestStoreRejectsCorruptAndRebuildsIndex(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("hello blob")
	dg := digestOf(body)
	w := st.NewBlobWriter(dg, "r/x", nil)
	_, _ = w.Write(body)
	if err := w.Commit(); err != nil {
		t.Fatal(err)
	}
	bad := st.NewBlobWriter(digestOf([]byte("other")), "r/x", nil)
	_, _ = bad.Write(body)
	if err := bad.Commit(); err == nil {
		t.Fatal("digest mismatch must not be committed")
	}
	if st.Count() != 1 || st.Used() != int64(len(body)) {
		t.Fatalf("count=%d used=%d", st.Count(), st.Used())
	}
	st2, err := OpenStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Count() != 1 || st2.Used() != int64(len(body)) {
		t.Fatalf("index not rebuilt: count=%d used=%d", st2.Count(), st2.Used())
	}
	f, _, release, ok := st2.OpenBlob(dg, "r/x")
	if !ok {
		t.Fatal("blob not readable after reopen")
	}
	if st2.Remove(dg) != 0 {
		t.Fatal("open blob must not be removable")
	}
	release()
	f.Close()
	if st2.Remove(dg) != int64(len(body)) || st2.Count() != 0 {
		t.Fatal("remove after release failed")
	}
}

func TestNormRegistry(t *testing.T) {
	for in, want := range map[string]string{
		"https://index.docker.io/v1/": "docker.io", "docker.io": "docker.io", "registry-1.docker.io": "docker.io",
		"https://ghcr.io": "ghcr.io", "https://ghcr.io/v2/bigbadbyte/x": "ghcr.io", "GHCR.IO": "ghcr.io",
		"123.dkr.ecr.eu-west-1.amazonaws.com": "123.dkr.ecr.eu-west-1.amazonaws.com", "http://10.0.0.1:5000": "10.0.0.1:5000",
	} {
		if got := NormRegistry(in); got != want {
			t.Errorf("NormRegistry(%q)=%q want %q", in, got, want)
		}
	}
}
