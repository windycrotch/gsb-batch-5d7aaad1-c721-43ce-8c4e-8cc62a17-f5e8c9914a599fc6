package dnsfwd

import (
	"context"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// upstreamServer runs a real UDP+TCP DNS server answering from zone() on
// 127.0.0.1; truncUDP makes every UDP reply truncated (forces TCP).
func upstreamServer(t *testing.T, truncUDP bool) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	pcs, ln, err := Listen(ctx, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := pcs[0].LocalAddr().String()
	h := handlerFunc(func(_ context.Context, _ netip.Addr, b []byte, udp bool) []byte {
		var m dnsmessage.Message
		if m.Unpack(b) != nil || len(m.Questions) != 1 {
			return nil
		}
		r := zone(m.Questions[0])
		r.Header.ID = m.Header.ID
		if udp && truncUDP {
			r.Header.Truncated, r.Answers, r.Authorities = true, nil, nil
		}
		out, _ := r.Pack()
		return out
	})
	go func() { _ = (&Server{H: h}).Serve(ctx, pcs, ln) }()
	return addr
}

type handlerFunc func(context.Context, netip.Addr, []byte, bool) []byte

func (f handlerFunc) Handle(ctx context.Context, src netip.Addr, b []byte, udp bool) []byte {
	return f(ctx, src, b, udp)
}

func TestPlainDNSUDPAndTCPFallback(t *testing.T) {
	q := dnsmessage.Question{Name: dnsmessage.MustNewName("dual.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
	for _, trunc := range []bool{false, true} {
		addr := upstreamServer(t, trunc)
		retried := 0
		p := &PlainDNS{OnRetry: func(string) { retried++ }}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		m, err := p.Exchange(ctx, addr, q, false)
		cancel()
		if err != nil || len(m.Answers) != 1 {
			t.Fatalf("trunc=%v: %v %+v", trunc, err, m)
		}
		if (retried == 1) != trunc {
			t.Errorf("trunc=%v: TCP retries %d", trunc, retried)
		}
	}
}

// End to end: a client on "the runner subnet" (127.0.0.0/8 here) asks the
// forwarder over UDP and TCP; the forwarder asks a real upstream.
func TestServerEndToEnd(t *testing.T) {
	up := upstreamServer(t, false)
	r := NewResolver(Options{Admit: netip.MustParsePrefix("127.0.0.0/8").Contains, Servers: func() []string { return []string{up} },
		Retry: RetryConfig{Timeout: time.Second, Attempts: 2}, Cache: CacheConfig{MaxTTL: time.Hour}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pcs, ln, err := Listen(ctx, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := pcs[0].LocalAddr().String()
	go func() { _ = (&Server{H: r}).Serve(ctx, pcs, ln) }()
	q := dnsmessage.Question{Name: dnsmessage.MustNewName("dual.example."), Type: dnsmessage.TypeAAAA, Class: dnsmessage.ClassINET}
	for _, network := range []string{"udp", "tcp"} {
		p := &PlainDNS{}
		cctx, ccancel := context.WithTimeout(ctx, 2*time.Second)
		m, err := p.exchange(cctx, network, addr, q, false)
		ccancel()
		if err != nil {
			t.Fatalf("%s: %v", network, err)
		}
		if hasType(m.Answers, dnsmessage.TypeAAAA) || m.Header.RCode != dnsmessage.RCodeSuccess {
			t.Fatalf("%s: default policy onlyIfNoA: NODATA, got %v %v", network, m.Header.RCode, types(m))
		}
	}
	if rc, n, err := Probe(ctx, addr, "dual.example"); err != nil || rc != "NOERROR" || n != 1 {
		t.Fatalf("probe: %s %d %v", rc, n, err)
	}
}

func TestControlSocket(t *testing.T) {
	r, _ := newTestResolver(t, &fakeEx{})
	cl := r.opts.Clients
	sock := filepath.Join(t.TempDir(), "ctl.sock")
	ln, err := ListenUnix(sock, 0o660)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: Control(r, cl)}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	c := NewControlClient(sock)
	ctx := context.Background()
	ip := netip.MustParseAddr("10.213.0.7")
	if err := c.Register(ctx, ip, Client{Profile: "gloss", ScaleSet: "g", Driver: "github", AAAA: PolicyStrip}); err != nil {
		t.Fatal(err)
	}
	if got, ok := cl.Lookup(ip); !ok || got.Profile != "gloss" || got.AAAA != PolicyStrip {
		t.Fatalf("registered %+v %v", got, ok)
	}
	if err := c.Register(ctx, ip, Client{AAAA: "bogus"}); err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("bad policy must be refused: %v", err)
	}
	if err := c.Sync(ctx, map[netip.Addr]Client{runnerIP: {Profile: "root", AAAA: PolicyPass}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := cl.Lookup(ip); ok || cl.Len() != 1 {
		t.Fatal("sync must replace the set")
	}
	if err := c.Unregister(ctx, runnerIP); err != nil || cl.Len() != 0 {
		t.Fatalf("unregister: %v %d", err, cl.Len())
	}
	ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA)
	s, err := c.Stats(ctx)
	if err != nil || !s.Up || s.CacheEntries != 1 || len(s.Profiles) != 1 {
		t.Fatalf("stats %+v %v", s, err)
	}
}

func TestServerList(t *testing.T) {
	host := []netip.Addr{netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("192.0.2.11")}
	l, err := NewServerList([]string{"host", "9.9.9.9", "192.0.2.10:53"}, func() []netip.Addr { return host }, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock{t: time.Unix(0, 0)}
	l.now = clk.now
	var changed []string
	l.OnChange = func(_, cur []string) { changed = cur }
	if got := strings.Join(l.Servers(), ","); got != "192.0.2.10:53,192.0.2.11:53,9.9.9.9:53" {
		t.Fatalf("expanded %s", got)
	}
	host = host[1:]
	if got := strings.Join(l.Servers(), ","); !strings.HasPrefix(got, "192.0.2.10") {
		t.Fatalf("re-read only after the interval: %s", got)
	}
	clk.add(2 * time.Minute)
	if got := strings.Join(l.Servers(), ","); got != "192.0.2.11:53,9.9.9.9:53,192.0.2.10:53" || changed == nil {
		t.Fatalf("after the interval: %s (changed %v)", got, changed)
	}
	for _, bad := range []string{"dns.google", "127.0.0.53", "2001:db8::1", "0.0.0.0"} {
		if _, err := ParseUpstream(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := NewServerList(nil, nil, time.Minute); err == nil {
		t.Error("empty list accepted")
	}
}

func TestSilentClients(t *testing.T) {
	clk := &clock{t: time.Unix(1000, 0)}
	c := NewClients(Client{AAAA: PolicyOnlyIfNoA})
	c.now = clk.now
	a, b := netip.MustParseAddr("10.213.0.2"), netip.MustParseAddr("10.213.0.3")
	c.Sync(map[netip.Addr]Client{a: {Profile: "root", AAAA: PolicyOnlyIfNoA}, b: {Profile: "root", AAAA: PolicyOnlyIfNoA}})
	clk.add(30 * time.Second)
	c.Lookup(a)
	if c.Silent(SilentGrace) != 0 {
		t.Fatal("within the grace period nobody is silent")
	}
	clk.add(40 * time.Second)
	if c.Silent(SilentGrace) != 1 {
		t.Fatalf("b never asked: silent=%d", c.Silent(SilentGrace))
	}
	// a re-sync keeps the history of runners that stay
	c.Sync(map[netip.Addr]Client{a: {Profile: "root", AAAA: PolicyOnlyIfNoA}, b: {Profile: "root", AAAA: PolicyOnlyIfNoA}})
	if c.Silent(SilentGrace) != 1 {
		t.Fatal("sync must not reset history")
	}
	c.Set(b, Client{Profile: "gloss", AAAA: PolicyPass}) // new runner on a reused IP
	if c.Silent(SilentGrace) != 0 {
		t.Fatal("a new runner on a reused IP starts a fresh grace period")
	}
}

// Load: many concurrent clients on separate sockets all get answers.
func TestServerUnderLoad(t *testing.T) {
	r := NewResolver(Options{Admit: netip.MustParsePrefix("127.0.0.0/8").Contains, Servers: func() []string { return []string{"192.0.2.53:53"} },
		Retry: RetryConfig{Timeout: time.Second, Attempts: 2}, Cache: CacheConfig{MaxTTL: time.Hour}, Ex: &fakeEx{}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pcs, ln, err := Listen(ctx, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := pcs[0].LocalAddr().String()
	go func() { _ = (&Server{H: r}).Serve(ctx, pcs, ln) }()
	q := dnsmessage.Question{Name: dnsmessage.MustNewName("dual.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
	var wg sync.WaitGroup
	var mu sync.Mutex
	fails := 0
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// like a stub resolver: UDP is lossy, a busy host may drop a
			// datagram; a client retries (glibc: attempts:2, timeout:5). The
			// server must answer every client, not every first datagram.
			var err error
			for attempt := 0; attempt < 4; attempt++ {
				cctx, ccancel := context.WithTimeout(ctx, 3*time.Second)
				_, err = (&PlainDNS{}).exchange(cctx, "udp", addr, q, false)
				ccancel()
				if err == nil {
					return
				}
			}
			mu.Lock()
			fails++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if fails > 0 {
		t.Fatalf("%d of 200 concurrent clients got no answer in 4 attempts", fails)
	}
}
