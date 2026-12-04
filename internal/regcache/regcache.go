package regcache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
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

// Options configures a RegistryCache.
type Options struct {
	// Registries the registry cache may contact, by name as used in image references
	// ("docker.io", "ghcr.io", "123.dkr.ecr.eu-west-1.amazonaws.com", ...).
	// Requests for any other registry are refused (no open proxy).
	Registries []string
	// Insecure registries are reached over plain http (tests, local registries).
	Insecure []string
	// UpstreamTimeout bounds manifest requests upstream (default 30s);
	// blob transfers get BlobTimeout (default 30m).
	UpstreamTimeout time.Duration
	BlobTimeout     time.Duration
	// Room, if set, is asked before storing n more bytes (cap enforcement).
	Room func(n int64) bool
	// StaleOnError serves a cached manifest when the upstream registry can't
	// be reached (transport error, timeout, 5xx; never on 401/403/404), if
	// the image is public (fetched anonymously before) or this runner pulled
	// it before, and the last successful check is within StaleMaxAge.
	StaleOnError bool
	StaleMaxAge  time.Duration
	// Tags persists tag -> digest and the public marker (required for
	// StaleOnError; nil disables it).
	Tags *Tags
	// CredsGrace bounds how long a manifest request that upstream denied
	// while anonymous (401/403) waits for relayed runner credentials before
	// the refusal is final (rfc GHA-030): the actions runner logs in and
	// pulls immediately, so the login relay can otherwise lose the race.
	// Only anonymous private pulls ever wait; public pulls never do.
	// 0 = the default (10s), negative = disabled.
	CredsGrace time.Duration
	// Rules override UpstreamTimeout, StaleOnError, StaleMaxAge and caching
	// per image (rfc GHA-010); nil = the values above for every image.
	Rules *Rules
	// Transport for upstream requests (tests); nil = remote.DefaultTransport.
	Transport http.RoundTripper
	Logger    *slog.Logger
}

// RegistryCache serves the runner-facing registry API.
type RegistryCache struct {
	o        Options
	runners  *Runners
	store    *Store
	allowed  map[string]bool
	insecure map[string]bool
	log      *slog.Logger
	stats    Stats
}

// Stats are cumulative counters (exported as metrics by the caller).
type Stats struct {
	ManifestHits, ManifestMisses  atomic.Int64
	BlobHits, BlobMisses          atomic.Int64
	BytesFromCache, BytesUpstream atomic.Int64
	Refused, UnknownRunner        atomic.Int64
	StaleServed                   atomic.Int64 // cached manifests served during an upstream outage
	UpstreamHEAD, UpstreamGET     atomic.Int64
	NotStored                     atomic.Int64 // streamed but not cached (full, mismatch)
	Evicted, EvictedBytes         atomic.Int64 // removed by the sweeper

	sweepStats // per-reason / per-rule numbers (not JSON-visible: unexported)
}

// sweepStats holds the labeled eviction numbers behind Stats.mu.
type sweepStats struct {
	mu          sync.Mutex
	evictedBy   map[string][2]int64 // reason -> {objects, bytes}
	ruleBytes   map[string]int64    // rule -> bytes held (last sweep)
	pinnedBytes int64
}

// RecordSweep adds a sweep's evictions and the current per-rule usage.
func (s *Stats) RecordSweep(r SweepResult, byRule map[string]int64, pinned int64) {
	s.Evicted.Add(int64(r.Removed))
	s.EvictedBytes.Add(r.Freed)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.evictedBy == nil {
		s.evictedBy = map[string][2]int64{}
	}
	for reason, b := range r.ByReason {
		v := s.evictedBy[reason]
		v[0] += int64(r.CountByReason[reason])
		v[1] += b
		s.evictedBy[reason] = v
	}
	s.ruleBytes = byRule
	s.pinnedBytes = pinned
}

// Labeled returns the per-reason and per-rule numbers as flat keys for
// /stats: "evicted:<reason>", "evictedBytes:<reason>", "ruleBytes:<rule>".
func (s *Stats) Labeled() (map[string]int64, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int64{}
	for reason, v := range s.evictedBy {
		out["evicted:"+reason] = v[0]
		out["evictedBytes:"+reason] = v[1]
	}
	for rule, b := range s.ruleBytes {
		out["ruleBytes:"+rule] = b
	}
	return out, s.pinnedBytes
}

// New creates a RegistryCache.
func New(o Options, runners *Runners, store *Store) *RegistryCache {
	if o.UpstreamTimeout <= 0 {
		o.UpstreamTimeout = 30 * time.Second
	}
	if o.BlobTimeout <= 0 {
		o.BlobTimeout = 30 * time.Minute
	}
	if o.StaleMaxAge <= 0 {
		o.StaleMaxAge = 7 * 24 * time.Hour
	}
	if o.CredsGrace == 0 {
		o.CredsGrace = 10 * time.Second
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Transport == nil {
		o.Transport = remote.DefaultTransport
	}
	g := &RegistryCache{o: o, runners: runners, store: store, allowed: map[string]bool{}, insecure: map[string]bool{}, log: o.Logger}
	for _, r := range o.Registries {
		g.allowed[NormRegistry(r)] = true
	}
	for _, r := range o.Insecure {
		g.insecure[NormRegistry(r)] = true
	}
	return g
}

// Stats returns the registry cache's counters.
func (g *RegistryCache) Stats() *Stats { return &g.stats }

var (
	reManifest = regexp.MustCompile(`^/v2/r/([A-Za-z0-9_-]{16,128})/([^/]+)/(.+)/manifests/([^/]+)$`)
	reBlob     = regexp.MustCompile(`^/v2/r/([A-Za-z0-9_-]{16,128})/([^/]+)/(.+)/blobs/(sha256:[a-f0-9]{64})$`)
	reBase     = regexp.MustCompile(`^/v2/(r/[^/]+/[^/]+/?)?$`)
	reRepo     = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$`)
	reRef      = regexp.MustCompile(`^(?:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}|sha256:[a-f0-9]{64})$`)
)

// ServeHTTP implements the read-only OCI distribution API subset Docker,
// containerd and BuildKit use for pulls.
func (g *RegistryCache) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "pull only")
		return
	}
	p := r.URL.Path
	switch {
	case reBase.MatchString(p):
		w.WriteHeader(http.StatusOK)
	case reManifest.MatchString(p):
		m := reManifest.FindStringSubmatch(p)
		g.manifest(&pullReq{w: w, r: r, token: m[1], reg: m[2], repo: m[3], ref: m[4]})
	case reBlob.MatchString(p):
		m := reBlob.FindStringSubmatch(p)
		g.blob(&pullReq{w: w, r: r, token: m[1], reg: m[2], repo: m[3], ref: m[4]})
	default:
		writeErr(w, http.StatusNotFound, "NAME_UNKNOWN", "not found")
	}
}

// pullReq bundles the values of one runner request for a manifest or blob.
type pullReq struct {
	w     http.ResponseWriter
	r     *http.Request
	token string // runner token from the path
	reg   string // registry; normalized once check succeeds
	repo  string
	ref   string // tag or digest (manifests), digest (blobs)
	key   string // grantKey(reg, repo), set after check
}

// upstreamReq is what a manifest request needs to talk to the upstream
// registry: the repository, the image's effective settings and the remote
// options (runner credentials, request context, transport).
type upstreamReq struct {
	ctx  context.Context
	rr   name.Repository
	set  Settings
	opts []remote.Option
}

// check validates token, registry and repository. Returns the normalized
// registry or writes an error.
func (g *RegistryCache) check(w http.ResponseWriter, token, reg, repo string) (string, bool) {
	if !g.runners.Known(token) {
		g.stats.UnknownRunner.Add(1)
		writeErr(w, http.StatusUnauthorized, "UNAUTHORIZED", "unknown runner")
		return "", false
	}
	reg = NormRegistry(reg)
	if !g.allowed[reg] {
		writeErr(w, http.StatusNotFound, "NAME_UNKNOWN", "registry not served by this registry cache")
		return "", false
	}
	if !reRepo.MatchString(repo) {
		writeErr(w, http.StatusBadRequest, "NAME_INVALID", "bad repository name")
		return "", false
	}
	return reg, true
}

func (g *RegistryCache) repoRef(reg, repo string) (name.Repository, error) {
	opts := []name.Option{name.StrictValidation}
	if g.insecure[reg] {
		opts = append(opts, name.Insecure)
	}
	host := reg
	if reg == "docker.io" {
		host = name.DefaultRegistry // index.docker.io
	}
	return name.NewRepository(host+"/"+repo, opts...)
}

func (g *RegistryCache) remoteOpts(ctx context.Context, auth authn.Authenticator) []remote.Option {
	return []remote.Option{remote.WithAuth(auth), remote.WithContext(ctx), remote.WithTransport(g.o.Transport)}
}

func upstreamStatus(err error) int {
	var te *transport.Error
	if errors.As(err, &te) && te.StatusCode != 0 {
		return te.StatusCode
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

// manifest serves a manifest: access is decided upstream with the runner's
// own credentials (HEAD), the body comes from the cache when present.
func (g *RegistryCache) manifest(pr *pullReq) {
	w := pr.w
	reg, ok := g.check(w, pr.token, pr.reg, pr.repo)
	if !ok {
		return
	}
	pr.reg = reg
	if !reRef.MatchString(pr.ref) {
		writeErr(w, http.StatusBadRequest, "MANIFEST_INVALID", "bad reference")
		return
	}
	rr, err := g.repoRef(reg, pr.repo)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "NAME_INVALID", err.Error())
		return
	}
	pr.key = grantKey(reg, pr.repo)
	set := g.settings(pr.key)
	ctx, cancel := context.WithTimeout(pr.r.Context(), set.UpstreamTimeout)
	defer cancel()
	auth, anonymous := g.runners.auth(pr.token, reg)
	up := upstreamReq{ctx: ctx, rr: rr, set: set, opts: g.remoteOpts(ctx, auth)}
	dg, stale, ok := g.resolve(pr, &up, anonymous)
	if !ok {
		return
	}
	body, mt, ok := g.manifestBody(pr, &up, dg, stale)
	if !ok {
		return
	}
	g.runners.grant(pr.token, reg, pr.repo, dg)
	g.runners.grant(pr.token, reg, pr.repo, children(body)...)
	w.Header().Set("Content-Type", mt)
	w.Header().Set("Docker-Content-Digest", dg)
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	w.WriteHeader(http.StatusOK)
	if pr.r.Method == http.MethodGet {
		_, _ = w.Write(body)
	}
}

// resolve is the access decision: upstream, as this runner. Never from
// cache alone, except during an upstream outage for images known to be
// public or already pulled by this runner (stale-on-error). It returns the
// manifest digest and whether it is a stale answer; on refusal it writes
// the error and returns ok=false.
func (g *RegistryCache) resolve(pr *pullReq, up *upstreamReq, anonymous bool) (dg string, stale, ok bool) {
	var mref name.Reference = up.rr.Tag(pr.ref)
	if strings.HasPrefix(pr.ref, "sha256:") {
		mref = up.rr.Digest(pr.ref)
	}
	g.stats.UpstreamHEAD.Add(1)
	desc, err := remote.Head(mref, up.opts...)
	if err != nil && anonymous && g.o.CredsGrace > 0 {
		if code := upstreamStatus(err); code == http.StatusUnauthorized || code == http.StatusForbidden {
			// rfc GHA-030: the login relay may be a beat behind the pull.
			if a, anon := g.runners.waitCreds(up.ctx, pr.token, pr.reg, g.o.CredsGrace); !anon {
				up.opts = g.remoteOpts(up.ctx, a)
				anonymous = false
				g.stats.UpstreamHEAD.Add(1)
				desc, err = remote.Head(mref, up.opts...)
				if err == nil {
					g.log.Info("manifest authorized after credentials arrived", "registry", pr.reg, "repo", pr.repo, "ref", pr.ref)
				}
			}
		}
	}
	if err != nil {
		code := upstreamStatus(err)
		if d, ok := g.staleDigest(up.set, pr, code); ok {
			return d, true, true
		}
		g.stats.Refused.Add(1)
		g.log.Info("manifest refused by upstream", "registry", pr.reg, "repo", pr.repo, "ref", pr.ref, "status", code)
		writeErr(pr.w, code, "DENIED", http.StatusText(code))
		return "", false, false
	}
	dg = desc.Digest.String()
	if g.o.Tags != nil {
		g.o.Tags.Resolved(pr.reg, pr.repo, pr.ref, dg, anonymous)
	}
	g.runners.pulled(pr.token, pr.reg, pr.repo, pr.ref)
	return dg, false, true
}

// manifestBody returns the body and media type of manifest dg: from the
// cache, or fetched upstream (and stored unless the image's rule says
// cache: false). A stale answer is only served from the cache. On failure
// it writes the error and returns ok=false.
func (g *RegistryCache) manifestBody(pr *pullReq, up *upstreamReq, dg string, stale bool) (body []byte, mt string, ok bool) {
	body, mt, cached := g.store.Manifest(dg, pr.key)
	switch {
	case stale && !cached:
		// outage and the manifest body is gone (evicted): nothing to serve
		writeErr(pr.w, http.StatusBadGateway, "UNAVAILABLE", "upstream unreachable and image not cached")
		return nil, "", false
	case stale:
		g.stats.StaleServed.Add(1)
		g.log.Warn("upstream unreachable; serving cached manifest", "registry", pr.reg, "repo", pr.repo, "ref", pr.ref, "digest", dg[:19])
	}
	if cached {
		g.stats.ManifestHits.Add(1)
		return body, mt, true
	}
	g.stats.ManifestMisses.Add(1)
	g.stats.UpstreamGET.Add(1)
	d, err := remote.Get(up.rr.Digest(dg), up.opts...)
	if err != nil {
		code := upstreamStatus(err)
		writeErr(pr.w, code, "DENIED", http.StatusText(code))
		return nil, "", false
	}
	body, mt = d.Manifest, string(d.MediaType)
	if !up.set.Cache {
		g.stats.NotStored.Add(1) // cache: false for this image (rfc GHA-010)
	} else if err := g.store.PutManifest(dg, mt, pr.key, body, g.o.Room); err != nil {
		g.stats.NotStored.Add(1)
		g.log.Warn("manifest not cached", "digest", dg[:19], "err", err)
	}
	return body, mt, true
}

// settings returns the effective per-image settings for "<registry>/<repo>".
func (g *RegistryCache) settings(key string) Settings {
	if g.o.Rules == nil {
		return Settings{Rule: DefaultRule, StaleOnError: g.o.StaleOnError, StaleMaxAge: g.o.StaleMaxAge,
			UpstreamTimeout: g.o.UpstreamTimeout, Cache: true}
	}
	s := g.o.Rules.For(key)
	if s.UpstreamTimeout <= 0 {
		s.UpstreamTimeout = g.o.UpstreamTimeout
	}
	if s.StaleMaxAge <= 0 {
		s.StaleMaxAge = g.o.StaleMaxAge
	}
	return s
}

// staleDigest decides whether a cached manifest may be served for ref while
// upstream answered code. Only outages qualify (no answer, timeout, 5xx);
// 401/403/404 and other client errors are upstream's decision.
func (g *RegistryCache) staleDigest(set Settings, pr *pullReq, code int) (string, bool) {
	token, reg, repo, ref := pr.token, pr.reg, pr.repo, pr.ref
	if !set.StaleOnError || g.o.Tags == nil {
		return "", false
	}
	if code < 500 && code != http.StatusGatewayTimeout && code != http.StatusBadGateway {
		return "", false
	}
	var dg string
	var checked time.Time
	if strings.HasPrefix(ref, "sha256:") {
		dg = ref
		if at, ok := g.o.Tags.Public(dg); ok {
			checked = at
		}
	} else {
		d, at, ok := g.o.Tags.Lookup(reg, repo, ref)
		if !ok {
			return "", false
		}
		dg, checked = d, at
	}
	if time.Since(checked) > set.StaleMaxAge {
		return "", false
	}
	if _, public := g.o.Tags.Public(dg); public {
		return dg, true
	}
	if g.runners.hasPulled(token, reg, repo, ref) {
		return dg, true // private, but this runner proved access earlier
	}
	return "", false
}

// children lists digests a manifest or index references.
func children(body []byte) []string {
	var m struct {
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
		Layers []struct {
			Digest string `json:"digest"`
		} `json:"layers"`
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
	}
	if json.Unmarshal(body, &m) != nil {
		return nil
	}
	var out []string
	add := func(d string) {
		if reDigest.MatchString(d) {
			out = append(out, d)
		}
	}
	add(m.Config.Digest)
	for _, l := range m.Layers {
		add(l.Digest)
	}
	for _, c := range m.Manifests {
		add(c.Digest)
	}
	return out
}

// blob serves a blob: from the cache if this runner was granted it (by a
// manifest upstream accepted for it, or an earlier upstream fetch),
// otherwise streamed from upstream with the runner's own credentials.
func (g *RegistryCache) blob(pr *pullReq) {
	reg, ok := g.check(pr.w, pr.token, pr.reg, pr.repo)
	if !ok {
		return
	}
	pr.reg = reg
	pr.key = grantKey(reg, pr.repo)
	if g.runners.granted(pr.token, reg, pr.repo, pr.ref) && g.serveCachedBlob(pr) {
		return
	}
	g.blobUpstream(pr)
}

// serveCachedBlob writes blob pr.ref from the store; false if not cached.
func (g *RegistryCache) serveCachedBlob(pr *pullReq) bool {
	f, size, release, ok := g.store.OpenBlob(pr.ref, pr.key)
	if !ok {
		return false
	}
	defer release()
	defer f.Close()
	g.stats.BlobHits.Add(1)
	w := pr.w
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Docker-Content-Digest", pr.ref)
	w.Header().Set("Content-Length", fmt.Sprint(size))
	w.WriteHeader(http.StatusOK)
	if pr.r.Method == http.MethodGet {
		n, _ := io.Copy(w, f)
		g.stats.BytesFromCache.Add(n)
	}
	return true
}

// blobUpstream fetches the blob upstream with THIS runner's credentials
// (not granted or not cached); upstream's answer is the access decision.
func (g *RegistryCache) blobUpstream(pr *pullReq) {
	w, reg, dg := pr.w, pr.reg, pr.ref
	rr, err := g.repoRef(reg, pr.repo)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "NAME_INVALID", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(pr.r.Context(), g.o.BlobTimeout)
	defer cancel()
	auth, _ := g.runners.auth(pr.token, reg)
	l, err := remote.Layer(rr.Digest(dg), g.remoteOpts(ctx, auth)...)
	var rc io.ReadCloser
	if err == nil {
		rc, err = l.Compressed()
	}
	if err != nil {
		code := upstreamStatus(err)
		g.stats.Refused.Add(1)
		g.log.Info("blob refused by upstream", "registry", reg, "repo", pr.repo, "digest", dg[:19], "status", code)
		writeErr(w, code, "DENIED", http.StatusText(code))
		return
	}
	defer rc.Close()
	g.stats.BlobMisses.Add(1)
	g.stats.UpstreamGET.Add(1)
	g.runners.grant(pr.token, reg, pr.repo, dg)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Docker-Content-Digest", dg)
	if size, err := l.Size(); err == nil && size > 0 {
		w.Header().Set("Content-Length", fmt.Sprint(size))
	}
	w.WriteHeader(http.StatusOK)
	if pr.r.Method == http.MethodHead {
		return
	}
	g.relayBlob(pr, rc)
}

// relayBlob streams an upstream blob body to the runner and, unless the
// image's rule says cache: false, into the store at the same time.
func (g *RegistryCache) relayBlob(pr *pullReq, rc io.Reader) {
	if !g.settings(pr.key).Cache { // cache: false (rfc GHA-010): stream only
		n, _ := io.Copy(pr.w, rc)
		g.stats.BytesUpstream.Add(n)
		g.stats.NotStored.Add(1)
		return
	}
	bw := g.store.NewBlobWriter(pr.ref, pr.key, g.o.Room)
	n, cerr := io.Copy(io.MultiWriter(pr.w, bw), rc)
	g.stats.BytesUpstream.Add(n)
	if cerr != nil {
		bw.Abort()
		return
	}
	if err := bw.Commit(); err != nil {
		g.stats.NotStored.Add(1)
		if !errors.Is(err, ErrFull) {
			g.log.Warn("blob not cached", "digest", pr.ref[:19], "err", err)
		}
	}
}

func writeErr(w http.ResponseWriter, code int, errCode, msg string) {
	if code == http.StatusUnauthorized {
		// Registries always challenge on 401; clients (containerd, BuildKit,
		// go-containerregistry) treat a bare 401 as a hard error instead of
		// "this mirror can't serve it" and fall back less predictably.
		w.Header().Set("WWW-Authenticate", `Basic realm="runbox registry cache"`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"code": errCode, "message": msg}}})
}
