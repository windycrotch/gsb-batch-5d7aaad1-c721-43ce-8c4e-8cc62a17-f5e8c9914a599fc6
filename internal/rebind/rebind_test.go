package rebind

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeBind records binds and closes.
type fakeBind struct {
	mu     sync.Mutex
	bound  []string
	closed int
	fail   error
}

func (f *fakeBind) bind(l Listen) (io.Closer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return nil, f.fail
	}
	f.bound = append(f.bound, l.Addr)
	return CloserFunc(func() error { f.mu.Lock(); f.closed++; f.mu.Unlock(); return nil }), nil
}

func TestSetBindsRebindsAndRemembers(t *testing.T) {
	f := &fakeBind{}
	state := filepath.Join(t.TempDir(), "listen.json")
	b := New(f.bind, state)
	if _, _, bound := b.Current(); bound {
		t.Fatal("not bound before the first Set")
	}
	a := Listen{Addr: "10.213.0.1:53", Subnet: "10.213.0.0/24"}
	if err := b.Set(a, SourceDaemon); err != nil {
		t.Fatal(err)
	}
	if err := b.Set(a, SourceDaemon); err != nil || len(f.bound) != 1 {
		t.Fatalf("same address: no rebind, bound %v %v", f.bound, err)
	}
	c := Listen{Addr: "10.213.1.1:53", Subnet: "10.213.1.0/24"}
	if err := b.Set(c, SourceDaemon); err != nil || len(f.bound) != 2 || f.closed != 1 {
		t.Fatalf("changed address: close old, bind new: %v closed=%d %v", f.bound, f.closed, err)
	}
	if l, src, bound := b.Current(); l != c || src != SourceDaemon || !bound {
		t.Fatalf("current %v %s %v", l, src, bound)
	}
	// next start: remembered address
	f2 := &fakeBind{}
	b2 := New(f2.bind, state)
	l, ok, err := b2.Restore()
	if err != nil || !ok || l != c || f2.bound[0] != c.Addr {
		t.Fatalf("restore %v %v %v %v", l, ok, err, f2.bound)
	}
	if _, src, _ := b2.Current(); src != SourceState {
		t.Fatalf("source %s", src)
	}
	// the daemon confirming it turns the source to daemon without a rebind
	if err := b2.Set(c, SourceDaemon); err != nil || len(f2.bound) != 1 {
		t.Fatal("confirmation must not rebind")
	}
	b2.Close()
	if f2.closed != 1 {
		t.Fatal("close")
	}
}

func TestSetErrorsAndNoState(t *testing.T) {
	f := &fakeBind{fail: errors.New("address in use")}
	b := New(f.bind, "")
	if err := b.Set(Listen{Addr: "10.213.0.1:53"}, SourceConfig); err == nil {
		t.Fatal("bind error must surface")
	}
	if err := b.Set(Listen{Addr: "nonsense"}, SourceDaemon); err == nil {
		t.Fatal("bad address")
	}
	if _, ok, err := b.Restore(); ok || err != nil {
		t.Fatal("no state file: nothing to restore")
	}
	b2 := New(f.bind, filepath.Join(t.TempDir(), "missing.json"))
	if _, ok, err := b2.Restore(); ok || err != nil {
		t.Fatal("missing state file: nothing to restore")
	}
	t.Setenv("STATE_DIRECTORY", "/var/lib/gha-dns:/other")
	if StatePath() != "/var/lib/gha-dns/listen.json" {
		t.Fatal(StatePath())
	}
	t.Setenv("STATE_DIRECTORY", "")
	if StatePath() != "" {
		t.Fatal("no state dir")
	}
}

// Over a real unix socket: the daemon's announcement binds the service.
func TestAnnounceOverControlSocket(t *testing.T) {
	f := &fakeBind{}
	b := New(f.bind, "")
	sock := filepath.Join(t.TempDir(), "ctl.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	b.Routes(mux)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	ctx := context.Background()
	if err := Announce(ctx, sock, Listen{Addr: "10.213.0.1:5500"}); err != nil || len(f.bound) != 1 {
		t.Fatalf("announce: %v %v", err, f.bound)
	}
	f.fail = errors.New("cannot assign requested address")
	if err := Announce(ctx, sock, Listen{Addr: "10.213.9.1:5500"}); err == nil {
		t.Fatal("bind failure must reach the daemon")
	}
	if err := Announce(ctx, filepath.Join(t.TempDir(), "none.sock"), Listen{Addr: "10.213.0.1:53"}); err == nil {
		t.Fatal("no service: error")
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/listen", strings.NewReader("{")))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad body: %d", w.Code)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/listen", nil))
	// the failed rebind closed the old sockets: nothing bound, nothing claimed
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"addr":""`) || !strings.Contains(w.Body.String(), `"bound":false`) {
		t.Fatalf("GET /listen: %d %s", w.Code, w.Body)
	}
}
