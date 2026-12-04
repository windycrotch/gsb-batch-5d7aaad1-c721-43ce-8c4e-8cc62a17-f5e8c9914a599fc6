package dnsfwd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"
)

// Control is the daemon-facing API, on a unix socket only (never on the
// runner network):
//
//	PUT    /clients/<ip>   body Client: register one runner
//	DELETE /clients/<ip>   unregister
//	PUT    /clients        body {"<ip>": Client, ...}: replace the set (re-sync)
//	GET    /stats          Snapshot
//
// The socket's file permissions are the access control (0660).
func Control(r *Resolver, cl *Clients) http.Handler {
	mux := http.NewServeMux()
	ControlRoutes(mux, r, cl)
	return mux
}

// ControlRoutes adds the control API to mux (the service adds PUT/GET
// /listen next to it, rfc GHA-020).
func ControlRoutes(mux *http.ServeMux, r *Resolver, cl *Clients) {
	mux.HandleFunc("PUT /clients/{ip}", func(w http.ResponseWriter, req *http.Request) {
		ip, err := netip.ParseAddr(req.PathValue("ip"))
		var c Client
		if err == nil {
			err = decodeClient(req.Body, &c)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		cl.Set(ip, c)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /clients/{ip}", func(w http.ResponseWriter, req *http.Request) {
		if ip, err := netip.ParseAddr(req.PathValue("ip")); err == nil {
			cl.Delete(ip)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /clients", func(w http.ResponseWriter, req *http.Request) {
		var raw map[string]Client
		if err := json.NewDecoder(io.LimitReader(req.Body, 1<<20)).Decode(&raw); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		all := make(map[netip.Addr]Client, len(raw))
		for k, c := range raw {
			ip, err := netip.ParseAddr(k)
			if err != nil || Policy(c.AAAA) == nil {
				http.Error(w, fmt.Sprintf("bad client %q", k), http.StatusBadRequest)
				return
			}
			all[ip] = c
		}
		cl.Sync(all)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, _ *http.Request) {
		s := r.Stats().Snapshot()
		s.CacheEntries, s.Clients, s.SilentClients = r.CacheLen(), cl.Len(), cl.Silent(SilentGrace)
		s.CacheCapacity = r.CacheCapacity()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s)
	})
}

// SilentGrace: a runner registered this long without a single query can't
// reach the forwarder (it resolves GitHub within seconds of starting).
const SilentGrace = 60 * time.Second

func decodeClient(r io.Reader, c *Client) error {
	if err := json.NewDecoder(io.LimitReader(r, 4096)).Decode(c); err != nil {
		return errors.New("bad body")
	}
	if Policy(c.AAAA) == nil {
		return fmt.Errorf("aaaa: %q is not one of %s", c.AAAA, strings.Join(PolicyNames(), "|"))
	}
	return nil
}

// ControlClient talks to the forwarder's control socket (used by the daemon).
type ControlClient struct {
	hc *http.Client
}

// NewControlClient returns a client for the control socket at path.
func NewControlClient(path string) *ControlClient {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}}
	return &ControlClient{hc: &http.Client{Transport: tr, Timeout: 5 * time.Second}}
}

func (c *ControlClient) do(ctx context.Context, method, path string, body any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://dns"+path, rd)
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
		return fmt.Errorf("dns forwarder %s %s: %d %s", method, path, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// Register adds (or updates) one runner.
func (c *ControlClient) Register(ctx context.Context, ip netip.Addr, cl Client) error {
	return c.do(ctx, http.MethodPut, "/clients/"+ip.String(), cl)
}

// Unregister removes one runner.
func (c *ControlClient) Unregister(ctx context.Context, ip netip.Addr) error {
	return c.do(ctx, http.MethodDelete, "/clients/"+ip.String(), nil)
}

// Sync replaces the forwarder's client set.
func (c *ControlClient) Sync(ctx context.Context, all map[netip.Addr]Client) error {
	m := make(map[string]Client, len(all))
	for ip, cl := range all {
		m[ip.String()] = cl
	}
	return c.do(ctx, http.MethodPut, "/clients", m)
}

// Stats returns the forwarder's counters.
func (c *ControlClient) Stats(ctx context.Context) (Snapshot, error) {
	var s Snapshot
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://dns/stats", nil)
	resp, err := c.hc.Do(req)
	if err != nil {
		return s, err
	}
	defer resp.Body.Close()
	return s, json.NewDecoder(resp.Body).Decode(&s)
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

// Probe resolves name (A) through the forwarder at addr; used by the
// daemon's start check. Returns the rcode name and the A record count.
//
// From the host the query never comes from the runner subnet: Docker's
// "masquerade traffic from the runner subnet not leaving the bridge" rule
// rewrites even a query bound to the bridge IP, so the forwarder sees the
// host's public address. The forwarder answers its own host on the probe
// name only (see ProbeName), nothing else.
func Probe(ctx context.Context, addr, name string) (string, int, error) {
	q, err := probeQuestion(name)
	if err != nil {
		return "", 0, err
	}
	p := &PlainDNS{}
	m, err := p.Exchange(ctx, addr, q, false)
	if err != nil {
		return "", 0, err
	}
	n := 0
	for _, r := range m.Answers {
		if r.Header.Type == q.Type {
			n++
		}
	}
	return rcodeName(m.Header.RCode), n, nil
}
