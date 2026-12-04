package regcache

import (
	"context"
	"crypto/subtle"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
)

// Creds are registry credentials relayed by a runner's credential helper.
type Creds struct {
	Username string
	Secret   string
}

// runner is the in-memory state of one registered runner.
type runner struct {
	creds   map[string]Creds               // registry -> creds
	granted map[string]map[string]struct{} // registry/repo -> digests
	pulls   map[string]struct{}            // registry/repo:ref this runner resolved upstream
}

// Runners holds registered runner tokens, their credentials and grants.
// Safe for concurrent use.
type Runners struct {
	mu sync.Mutex
	by map[string]*runner // token -> state
}

func newRunnerState() *runner {
	return &runner{creds: map[string]Creds{}, granted: map[string]map[string]struct{}{}, pulls: map[string]struct{}{}}
}

// pulled records that a runner resolved reg/repo:ref upstream successfully.
func (rs *Runners) pulled(token, reg, repo, ref string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if r, ok := rs.by[token]; ok {
		r.pulls[tagKey(reg, repo, ref)] = struct{}{}
	}
}

// hasPulled reports whether a runner resolved reg/repo:ref upstream before.
func (rs *Runners) hasPulled(token, reg, repo, ref string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	r, ok := rs.by[token]
	if !ok {
		return false
	}
	_, ok = r.pulls[tagKey(reg, repo, ref)]
	return ok
}

// NewRunners returns an empty set.
func NewRunners() *Runners { return &Runners{by: map[string]*runner{}} }

// Register adds a runner token (idempotent: an existing runner keeps its
// credentials and grants).
func (rs *Runners) Register(token string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if _, ok := rs.by[token]; !ok {
		rs.by[token] = newRunnerState()
	}
}

// Unregister forgets a runner, its credentials and grants.
func (rs *Runners) Unregister(token string) {
	rs.mu.Lock()
	delete(rs.by, token)
	rs.mu.Unlock()
}

// Sync replaces the registered set with tokens (daemon re-sync after a
// registry cache or daemon restart). Runners in both keep their state.
func (rs *Runners) Sync(tokens []string) {
	keep := make(map[string]struct{}, len(tokens))
	for _, t := range tokens {
		keep[t] = struct{}{}
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for t := range rs.by {
		if _, ok := keep[t]; !ok {
			delete(rs.by, t)
		}
	}
	for t := range keep {
		if _, ok := rs.by[t]; !ok {
			rs.by[t] = newRunnerState()
		}
	}
}

// Len returns the number of registered runners.
func (rs *Runners) Len() int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return len(rs.by)
}

// Known reports whether token is registered. Constant-time per comparison is
// not needed for a map lookup by secret key, but tokens are high-entropy.
func (rs *Runners) Known(token string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	_, ok := rs.by[token]
	return ok
}

// SetCreds stores credentials for a registry; false if the token is unknown.
func (rs *Runners) SetCreds(token, registry string, c Creds) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	r, ok := rs.by[token]
	if !ok {
		return false
	}
	r.creds[registry] = c
	return true
}

// DeleteCreds removes credentials for a registry; false if the token is unknown.
func (rs *Runners) DeleteCreds(token, registry string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	r, ok := rs.by[token]
	if !ok {
		return false
	}
	delete(r.creds, registry)
	return true
}

// auth returns the runner's relayed credentials for a registry, or anonymous.
// The second result reports whether the request is anonymous.
func (rs *Runners) auth(token, registry string) (authn.Authenticator, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if r, ok := rs.by[token]; ok {
		if c, ok := r.creds[registry]; ok {
			return &authn.Basic{Username: c.Username, Password: c.Secret}, false
		}
	}
	return authn.Anonymous, true
}

// waitCreds waits up to grace for credentials for registry to be relayed
// for this runner (rfc GHA-030): the actions runner logs in and pulls
// immediately, so a private pull can arrive just before the login relay
// does. Returns anonymous if nothing arrives in time or ctx ends.
func (rs *Runners) waitCreds(ctx context.Context, token, registry string, grace time.Duration) (authn.Authenticator, bool) {
	deadline := time.Now().Add(grace)
	for {
		if a, anon := rs.auth(token, registry); !anon {
			return a, false
		}
		if time.Now().After(deadline) {
			return authn.Anonymous, true
		}
		select {
		case <-ctx.Done():
			return authn.Anonymous, true
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func grantKey(registry, repo string) string { return registry + "/" + repo }

// grant records that a runner may read digests in registry/repo.
func (rs *Runners) grant(token, registry, repo string, digests ...string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	r, ok := rs.by[token]
	if !ok {
		return
	}
	k := grantKey(registry, repo)
	if r.granted[k] == nil {
		r.granted[k] = map[string]struct{}{}
	}
	for _, d := range digests {
		r.granted[k][d] = struct{}{}
	}
}

// granted reports whether a runner may read a digest in registry/repo.
func (rs *Runners) granted(token, registry, repo, digest string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	r, ok := rs.by[token]
	if !ok {
		return false
	}
	_, ok = r.granted[grantKey(registry, repo)][digest]
	return ok
}

// equalToken compares secrets in constant time.
func equalToken(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// NormRegistry maps credential-helper server URLs to registry hosts:
// "https://index.docker.io/v1/" -> "docker.io", "https://ghcr.io/v2/x" -> "ghcr.io".
func NormRegistry(s string) string {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
	s = strings.SplitN(s, "/", 2)[0]
	s = strings.ToLower(s)
	switch s {
	case "index.docker.io", "registry-1.docker.io", "docker.io":
		return "docker.io"
	}
	return s
}
