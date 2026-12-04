package regcache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// Control is the daemon-facing API, served on a unix socket only (never on the
// runner network):
//
//	PUT    /runners/<token>     register (idempotent)
//	DELETE /runners/<token>     unregister (drops creds and grants)
//	PUT    /runners             body ["tok", ...]: replace the whole set (re-sync)
//	GET    /stats               counters and storage
//
// The socket's file permissions are the access control (0660, owned by the
// registry cache user, group of the daemon).
func Control(rs *Runners, g *RegistryCache, st *Store, limit func() int64) http.Handler {
	return ControlWith(rs, g, st, limit, nil)
}

// ControlWith is Control plus "listening" in /stats (1 while the public API
// is bound; rfc GHA-020). listening nil: not reported.
func ControlWith(rs *Runners, g *RegistryCache, st *Store, limit func() int64, listening func() bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /runners/{token}", func(w http.ResponseWriter, r *http.Request) {
		t := r.PathValue("token")
		if !validToken(t) {
			http.Error(w, "bad token", http.StatusBadRequest)
			return
		}
		rs.Register(t)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /runners/{token}", func(w http.ResponseWriter, r *http.Request) {
		rs.Unregister(r.PathValue("token"))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /runners", func(w http.ResponseWriter, r *http.Request) {
		var toks []string
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&toks); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		for _, t := range toks {
			if !validToken(t) {
				http.Error(w, "bad token", http.StatusBadRequest)
				return
			}
		}
		rs.Sync(toks)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, _ *http.Request) {
		s := g.Stats()
		var lim int64
		if limit != nil {
			lim = limit()
		}
		w.Header().Set("Content-Type", "application/json")
		lab, pinned := s.Labeled()
		out := map[string]int64{
			"runners": int64(rs.Len()), "objects": int64(st.Count()), "usedBytes": st.Used(), "limitBytes": lim,
			"manifestHits": s.ManifestHits.Load(), "manifestMisses": s.ManifestMisses.Load(),
			"blobHits": s.BlobHits.Load(), "blobMisses": s.BlobMisses.Load(),
			"bytesFromCache": s.BytesFromCache.Load(), "bytesUpstream": s.BytesUpstream.Load(),
			"refused": s.Refused.Load(), "unknownRunner": s.UnknownRunner.Load(),
			"upstreamHEAD": s.UpstreamHEAD.Load(), "upstreamGET": s.UpstreamGET.Load(), "notStored": s.NotStored.Load(),
			"staleServed": s.StaleServed.Load(), "evicted": s.Evicted.Load(), "evictedBytes": s.EvictedBytes.Load(),
			"reservedBytes": st.Reserved(), "pinnedBytes": pinned,
		}
		for k, v := range lab {
			out[k] = v
		}
		if listening != nil {
			out["listening"] = 0
			if listening() {
				out["listening"] = 1
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	return mux
}

func validToken(t string) bool {
	if len(t) < 16 || len(t) > 128 {
		return false
	}
	for _, c := range t {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// CredsHandler is the runner-facing credential relay, mounted on the public
// listener next to the registry API:
//
//	POST   /_runbox/creds            {"registry","username","secret"}  X-Runner-Token
//	DELETE /_runbox/creds/<registry>                                    X-Runner-Token
//
// Also under /_gha/ (runner images up to 0.23.0; rfc RBX-001). A runner can
// only set credentials for itself (its token). Unknown token: 401.
func CredsHandler(rs *Runners) http.Handler {
	mux := http.NewServeMux()
	for _, pre := range relayPrefixes {
		credsRoutes(mux, pre, rs)
	}
	return mux
}

// relayPrefixes: the credential relay's path prefixes (current, 0.2x images).
var relayPrefixes = []string{"/_runbox/", "/_gha/"}

func credsRoutes(mux *http.ServeMux, pre string, rs *Runners) {
	mux.HandleFunc("POST "+pre+"creds", func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("X-Runner-Token")
		var b struct {
			Registry string `json:"registry"`
			Username string `json:"username"`
			Secret   string `json:"secret"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&b); err != nil || b.Registry == "" {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		if !rs.SetCreds(tok, NormRegistry(b.Registry), Creds{Username: b.Username, Secret: b.Secret}) {
			http.Error(w, "unknown runner", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE "+pre+"creds/{registry...}", func(w http.ResponseWriter, r *http.Request) {
		if !rs.DeleteCreds(r.Header.Get("X-Runner-Token"), NormRegistry(r.PathValue("registry"))) {
			http.Error(w, "unknown runner", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// Public combines the registry API and the credential relay on one handler.
func Public(g *RegistryCache, rs *Runners) http.Handler {
	creds := CredsHandler(rs)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, pre := range relayPrefixes {
			if strings.HasPrefix(r.URL.Path, pre) {
				creds.ServeHTTP(w, r)
				return
			}
		}
		g.ServeHTTP(w, r)
	})
}

// Client talks to the registry cache's control socket (used by the daemon).
type Client struct {
	hc *http.Client
}

// NewClient returns a client for the control socket at path.
func NewClient(path string) *Client {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}}
	return &Client{hc: &http.Client{Transport: tr, Timeout: 5 * time.Second}}
}

func (c *Client) do(ctx context.Context, method, path string, body any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://registry-cache"+path, rd)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("registry cache %s %s: %d %s", method, path, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// Register adds a runner token.
func (c *Client) Register(ctx context.Context, token string) error {
	return c.do(ctx, http.MethodPut, "/runners/"+token, nil)
}

// Unregister removes a runner token.
func (c *Client) Unregister(ctx context.Context, token string) error {
	return c.do(ctx, http.MethodDelete, "/runners/"+token, nil)
}

// Sync replaces the registry cache's runner set.
func (c *Client) Sync(ctx context.Context, tokens []string) error {
	if tokens == nil {
		tokens = []string{}
	}
	return c.do(ctx, http.MethodPut, "/runners", tokens)
}

// Stats returns the registry cache's counters.
func (c *Client) Stats(ctx context.Context) (map[string]int64, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://registry-cache/stats", nil)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var m map[string]int64
	return m, json.NewDecoder(resp.Body).Decode(&m)
}

// ListenUnix creates the control socket with mode perm (removing a stale one).
func ListenUnix(path string, perm os.FileMode) (net.Listener, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, perm); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}
