// Package rebind lets a service listen on an address it can't detect
// itself (rfc GHA-020): the runner network's gateway IP, known only to the
// daemon. The service starts with its control socket; the daemon announces
// the address (PUT /listen); the service binds there, rebinds when it
// changes, and remembers it for its next start.
package rebind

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
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Listen is an announced address: where to bind and the runner subnet
// behind it (empty if unknown).
type Listen struct {
	Addr   string `json:"addr"`
	Subnet string `json:"subnet,omitempty"`
}

// Sources of the current address.
const (
	SourceConfig = "config" // explicit listen in the config
	SourceDaemon = "daemon" // announced by the runbox daemon
	SourceState  = "state"  // remembered from the last announcement
)

// BindFunc starts serving on l and returns what stops it (Close must
// release the address before returning, so a rebind to the same port works).
type BindFunc func(l Listen) (io.Closer, error)

// Binder owns the service's listening sockets.
type Binder struct {
	bind  BindFunc
	state string // file remembering the last announcement ("" = none)

	mu     sync.Mutex
	cur    Listen
	source string
	closer io.Closer
}

// New returns a Binder; state is the file to remember announcements in.
func New(bind BindFunc, state string) *Binder { return &Binder{bind: bind, state: state} }

// StatePath is <dir>/listen.json under systemd's $STATE_DIRECTORY ("" when
// unset: nothing is remembered).
func StatePath() string {
	if d := os.Getenv("STATE_DIRECTORY"); d != "" {
		return filepath.Join(strings.Split(d, ":")[0], "listen.json")
	}
	return ""
}

// Set binds l (rebinding if the address changed; same address and subnet:
// no-op). Announcements by the daemon are remembered.
func (b *Binder) Set(l Listen, source string) error {
	if _, err := netip.ParseAddrPort(l.Addr); err != nil {
		return fmt.Errorf("listen address %q: %w", l.Addr, err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closer != nil && l == b.cur {
		if source == SourceDaemon && b.source != SourceDaemon {
			b.source = source
			b.save(l)
		}
		return nil
	}
	if b.closer != nil {
		_ = b.closer.Close()
		b.closer = nil
	}
	c, err := b.bind(l)
	if err != nil {
		// the old sockets are closed: not listening anywhere now
		b.cur, b.source = Listen{}, ""
		return err
	}
	b.cur, b.source, b.closer = l, source, c
	if source == SourceDaemon {
		b.save(l)
	}
	return nil
}

// Restore binds the remembered address; false if there is none (or it
// can't be bound now: the daemon's next announcement fixes that).
func (b *Binder) Restore() (Listen, bool, error) {
	if b.state == "" {
		return Listen{}, false, nil
	}
	raw, err := os.ReadFile(b.state)
	if errors.Is(err, os.ErrNotExist) {
		return Listen{}, false, nil
	}
	var l Listen
	if err == nil {
		err = json.Unmarshal(raw, &l)
	}
	if err != nil {
		return Listen{}, false, fmt.Errorf("remembered listen address %s: %w", b.state, err)
	}
	if err := b.Set(l, SourceState); err != nil {
		return l, false, err
	}
	return l, true, nil
}

// Current returns the bound address and its source (zero while waiting).
func (b *Binder) Current() (Listen, string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cur, b.source, b.closer != nil
}

// Close stops serving.
func (b *Binder) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closer != nil {
		_ = b.closer.Close()
		b.closer = nil
	}
}

func (b *Binder) save(l Listen) {
	if b.state == "" {
		return
	}
	raw, _ := json.Marshal(l)
	tmp := b.state + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) == nil {
		_ = os.Rename(tmp, b.state)
	}
}

// Status is GET /listen.
type Status struct {
	Listen
	Source string `json:"source"`
	Bound  bool   `json:"bound"`
}

// Routes adds PUT /listen and GET /listen to mux.
func (b *Binder) Routes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /listen", func(w http.ResponseWriter, r *http.Request) {
		var l Listen
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&l); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		if err := b.Set(l, SourceDaemon); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /listen", func(w http.ResponseWriter, _ *http.Request) {
		l, src, bound := b.Current()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Status{Listen: l, Source: src, Bound: bound})
	})
}

// Announce tells the service behind the unix socket sock where to listen.
// It returns once the service is bound (or with its error).
func Announce(ctx context.Context, sock string, l Listen) error {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}
	hc := &http.Client{Transport: tr, Timeout: 10 * time.Second}
	defer tr.CloseIdleConnections()
	body, _ := json.Marshal(l)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://svc/listen", bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("announce %s to %s: %d %s", l.Addr, sock, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// CloserFunc adapts a function to io.Closer.
type CloserFunc func() error

// Close implements io.Closer.
func (f CloserFunc) Close() error { return f() }
