package dnsfwd

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

func TestAnswersAndCaches(t *testing.T) {
	ex := &fakeEx{}
	r, clk := newTestResolver(t, ex)
	m := ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA)
	if m.Header.RCode != dnsmessage.RCodeSuccess || len(m.Answers) != 1 || m.Answers[0].Header.TTL != 300 {
		t.Fatalf("answer %+v", m)
	}
	clk.add(100 * time.Second)
	m = ask(t, r, runnerIP, "DUAL.example.", dnsmessage.TypeA) // case-insensitive key
	if ex.count() != 1 {
		t.Fatalf("second query must come from the cache, upstream calls %d", ex.count())
	}
	if m.Answers[0].Header.TTL != 200 {
		t.Fatalf("TTL must count down in the cache: %d", m.Answers[0].Header.TTL)
	}
	clk.add(201 * time.Second) // expired: asks again
	ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA)
	if ex.count() != 2 {
		t.Fatalf("expired entry must be refreshed, calls %d", ex.count())
	}
}

func TestNegativeCachingUsesSOA(t *testing.T) {
	ex := &fakeEx{}
	r, clk := newTestResolver(t, ex)
	if m := ask(t, r, runnerIP, "nope.example.", dnsmessage.TypeA); m.Header.RCode != dnsmessage.RCodeNameError {
		t.Fatalf("rcode %v", m.Header.RCode)
	}
	clk.add(59 * time.Second)
	ask(t, r, runnerIP, "nope.example.", dnsmessage.TypeA)
	if ex.count() != 1 {
		t.Fatalf("NXDOMAIN cached for the SOA minimum (60s), calls %d", ex.count())
	}
	clk.add(2 * time.Second)
	ask(t, r, runnerIP, "nope.example.", dnsmessage.TypeA)
	if ex.count() != 2 {
		t.Fatalf("NXDOMAIN past the SOA minimum must be asked again, calls %d", ex.count())
	}
}

func TestFailoverToSecondServer(t *testing.T) {
	ex := &fakeEx{script: func(s string, q dnsmessage.Question, _ int) (*dnsmessage.Message, error) {
		if s == "192.0.2.53:53" {
			return nil, context.DeadlineExceeded // first server drops everything
		}
		return nil, nil
	}}
	r, _ := newTestResolver(t, ex)
	m := ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA)
	if m.Header.RCode != dnsmessage.RCodeSuccess || len(m.Answers) != 1 {
		t.Fatalf("second server must answer: %+v", m.Header)
	}
	snap := r.Stats().Snapshot()
	if len(snap.Upstreams) != 2 || snap.Upstreams[0].Results[ResultTimeout] != 1 || snap.Upstreams[1].Results[ResultOK] != 1 {
		t.Fatalf("upstream stats %+v", snap.Upstreams)
	}
}

func TestServfailIsRetriedNeverPassedOn(t *testing.T) {
	ex := &fakeEx{script: func(s string, q dnsmessage.Question, n int) (*dnsmessage.Message, error) {
		if n == 1 {
			return servfail(q), nil
		}
		return nil, nil
	}}
	r, _ := newTestResolver(t, ex, "192.0.2.53:53")
	if m := ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA); m.Header.RCode != dnsmessage.RCodeSuccess {
		t.Fatalf("SERVFAIL must be retried: %v", m.Header.RCode)
	}
}

func TestAllFailServfailThenStale(t *testing.T) {
	down := false
	var mu sync.Mutex
	ex := &fakeEx{script: func(string, dnsmessage.Question, int) (*dnsmessage.Message, error) {
		mu.Lock()
		defer mu.Unlock()
		if down {
			return nil, errDropped
		}
		return nil, nil
	}}
	r, clk := newTestResolver(t, ex)
	mu.Lock()
	down = true
	mu.Unlock()
	if m := ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA); m.Header.RCode != dnsmessage.RCodeServerFailure || len(m.Answers) != 0 {
		t.Fatalf("all upstreams down, nothing cached: SERVFAIL, got %v", m.Header.RCode)
	}
	mu.Lock()
	down = false
	mu.Unlock()
	ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA) // cached now
	clk.add(400 * time.Second)                             // expired
	mu.Lock()
	down = true
	mu.Unlock()
	m := ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA)
	if m.Header.RCode != dnsmessage.RCodeSuccess || len(m.Answers) != 1 || m.Answers[0].Header.TTL != staleTTL {
		t.Fatalf("stale answer expected (TTL %d): %+v", staleTTL, m)
	}
	if r.Stats().Snapshot().Profiles[0].StaleServed != 1 {
		t.Fatal("stale answer not counted")
	}
	clk.add(2 * time.Hour) // beyond serveStale
	if m := ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA); m.Header.RCode != dnsmessage.RCodeServerFailure {
		t.Fatalf("beyond serveStale: SERVFAIL, got %v", m.Header.RCode)
	}
}

// The bug (rfc GHA-018 §1): the A query is lost, the AAAA one answered. With
// onlyIfNoA the client never gets the AAAA alone.
func TestALostAAAAAnsweredGivesNoIPv6OnlyAnswer(t *testing.T) {
	for _, pol := range []string{PolicyOnlyIfNoA, PolicyStrip} {
		ex := &fakeEx{script: func(_ string, q dnsmessage.Question, _ int) (*dnsmessage.Message, error) {
			if q.Type == dnsmessage.TypeA {
				return nil, errDropped
			}
			return nil, nil
		}}
		r, _ := newTestResolver(t, ex)
		r.opts.Clients.Set(runnerIP, Client{Profile: "root", AAAA: pol})
		a := ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA)
		aaaa := ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeAAAA)
		if a.Header.RCode != dnsmessage.RCodeServerFailure {
			t.Errorf("%s: lost A must be SERVFAIL, got %v", pol, a.Header.RCode)
		}
		if hasType(aaaa.Answers, dnsmessage.TypeAAAA) {
			t.Errorf("%s: AAAA answered while A failed: the client would only see IPv6", pol)
		}
	}
	// pass: the old behaviour (documents the bug)
	ex := &fakeEx{script: func(_ string, q dnsmessage.Question, _ int) (*dnsmessage.Message, error) {
		if q.Type == dnsmessage.TypeA {
			return nil, errDropped
		}
		return nil, nil
	}}
	r, _ := newTestResolver(t, ex)
	r.opts.Clients.Set(runnerIP, Client{AAAA: PolicyPass})
	if !hasType(ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeAAAA).Answers, dnsmessage.TypeAAAA) {
		t.Error("pass must leave AAAA alone")
	}
}

func TestOnlyIfNoA(t *testing.T) {
	r, _ := newTestResolver(t, &fakeEx{})
	if m := ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeAAAA); m.Header.RCode != dnsmessage.RCodeSuccess || len(m.Answers) != 0 {
		t.Fatalf("name with A: AAAA must be NODATA, got %v %v", m.Header.RCode, types(m))
	}
	if m := ask(t, r, runnerIP, "v6only.example.", dnsmessage.TypeAAAA); !hasType(m.Answers, dnsmessage.TypeAAAA) {
		t.Fatal("IPv6-only name must still resolve")
	}
	// CNAME chain kept, AAAA at its end removed
	m := ask(t, r, runnerIP, "cname.example.", dnsmessage.TypeAAAA)
	if got := types(m); len(got) != 1 || got[0] != dnsmessage.TypeCNAME {
		t.Fatalf("CNAME chain: %v", got)
	}
	// A queries untouched
	if m := ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA); !hasType(m.Answers, dnsmessage.TypeA) {
		t.Fatal("A must pass")
	}
	if r.Stats().Snapshot().Profiles[0].AAAAFiltered != 2 {
		t.Fatalf("filtered count %+v", r.Stats().Snapshot().Profiles)
	}
}

func TestHTTPSHintsStripped(t *testing.T) {
	for pol, wantV6 := range map[string]bool{PolicyOnlyIfNoA: false, PolicyStrip: false, PolicyPass: true} {
		r, _ := newTestResolver(t, &fakeEx{})
		r.opts.Clients.Set(runnerIP, Client{AAAA: pol})
		m := ask(t, r, runnerIP, "svc.example.", dnsmessage.TypeHTTPS)
		if len(m.Answers) != 1 {
			t.Fatalf("%s: %v", pol, types(m))
		}
		h := m.Answers[0].Body.(*dnsmessage.HTTPSResource)
		_, v6 := h.GetParam(dnsmessage.SVCParamIPv6Hint)
		_, v4 := h.GetParam(dnsmessage.SVCParamIPv4Hint)
		if v6 != wantV6 || !v4 {
			t.Errorf("%s: ipv6hint=%v (want %v) ipv4hint=%v", pol, v6, wantV6, v4)
		}
	}
}

// Profiles with different policies share one cache entry (policies apply
// on the way out).
func TestPolicyPerClientSharedCache(t *testing.T) {
	ex := &fakeEx{}
	r, _ := newTestResolver(t, ex)
	other := netip.MustParseAddr("10.213.0.6")
	r.opts.Clients.Set(runnerIP, Client{Profile: "root", AAAA: PolicyOnlyIfNoA})
	r.opts.Clients.Set(other, Client{Profile: "gloss", AAAA: PolicyPass})
	if hasType(ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeAAAA).Answers, dnsmessage.TypeAAAA) {
		t.Fatal("root: onlyIfNoA")
	}
	if !hasType(ask(t, r, other, "dual.example.", dnsmessage.TypeAAAA).Answers, dnsmessage.TypeAAAA) {
		t.Fatal("gloss: pass")
	}
	if ex.count() != 2 { // AAAA once + A once (onlyIfNoA's check)
		t.Fatalf("one upstream query per name/type, got %d: %v", ex.count(), ex.calls)
	}
	snap := r.Stats().Snapshot()
	if len(snap.Profiles) != 2 || snap.Profiles[0].Profile != "gloss" || snap.Profiles[1].Profile != "root" {
		t.Fatalf("per profile stats %+v", snap.Profiles)
	}
}

func TestCoalescesConcurrentQueries(t *testing.T) {
	ex := &fakeEx{delay: 50 * time.Millisecond}
	r, _ := newTestResolver(t, ex)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = r.Handle(context.Background(), runnerIP, clientQuery(t, "dual.example.", dnsmessage.TypeA, 0), true)
		}()
	}
	wg.Wait()
	if ex.count() != 1 {
		t.Fatalf("20 concurrent identical queries -> one upstream query, got %d", ex.count())
	}
	if r.Stats().Snapshot().Coalesced == 0 {
		t.Fatal("coalesced queries not counted")
	}
}

func TestRefusesForeignSourcesAndRejectsJunk(t *testing.T) {
	r, _ := newTestResolver(t, &fakeEx{})
	if m := ask(t, r, netip.MustParseAddr("192.168.1.10"), "dual.example.", dnsmessage.TypeA); m.Header.RCode != dnsmessage.RCodeRefused {
		t.Fatalf("source outside the runner subnet: REFUSED, got %v", m.Header.RCode)
	}
	if r.Handle(context.Background(), runnerIP, []byte{1, 2, 3}, true) != nil {
		t.Fatal("junk shorter than a header: no reply")
	}
	if m := ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeALL); m.Header.RCode != dnsmessage.RCodeNotImplemented {
		t.Fatalf("ANY: NOTIMP (RFC 8482), got %v", m.Header.RCode)
	}
	two := dnsmessage.Message{Header: dnsmessage.Header{ID: 0x4242}, Questions: []dnsmessage.Question{
		{Name: dnsmessage.MustNewName("a."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET},
		{Name: dnsmessage.MustNewName("b."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}}}
	b, _ := two.Pack()
	var m dnsmessage.Message
	if err := m.Unpack(r.Handle(context.Background(), runnerIP, b, true)); err != nil || m.Header.RCode != dnsmessage.RCodeFormatError {
		t.Fatalf("two questions: FORMERR, got %v %v", m.Header.RCode, err)
	}
	if r.Stats().Snapshot().RefusedSource != 1 {
		t.Fatal("refused source not counted")
	}
}

func TestUnknownClientGetsDefaultAndIsCounted(t *testing.T) {
	r, _ := newTestResolver(t, &fakeEx{})
	ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA)
	if s := r.Stats().Snapshot(); s.UnknownClients != 1 || s.Profiles[0].Profile != "root" {
		t.Fatalf("unknown client: %+v", s)
	}
}

func TestTruncatesLargeUDPReplies(t *testing.T) {
	big := &fakeEx{script: func(_ string, q dnsmessage.Question, _ int) (*dnsmessage.Message, error) {
		m := zone(dnsmessage.Question{Name: dnsmessage.MustNewName("dual.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET})
		m.Questions = []dnsmessage.Question{q}
		for i := 0; i < 60; i++ {
			r := m.Answers[0]
			r.Header.Name = q.Name
			r.Body = &dnsmessage.AResource{A: [4]byte{192, 0, 2, byte(i)}}
			m.Answers = append(m.Answers, r)
		}
		return m, nil
	}}
	r, _ := newTestResolver(t, big)
	b := r.Handle(context.Background(), runnerIP, clientQuery(t, "many.example.", dnsmessage.TypeA, 0), true)
	var m dnsmessage.Message
	if err := m.Unpack(b); err != nil || !m.Header.Truncated || len(b) > 512 {
		t.Fatalf("plain DNS client (512 B): TC set, got tc=%v len=%d err=%v", m.Header.Truncated, len(b), err)
	}
	b = r.Handle(context.Background(), runnerIP, clientQuery(t, "many.example.", dnsmessage.TypeA, 0), false)
	if err := m.Unpack(b); err != nil || m.Header.Truncated || len(m.Answers) != 61 {
		t.Fatalf("TCP: full answer, got tc=%v n=%d", m.Header.Truncated, len(m.Answers))
	}
}

func TestCacheLRUBound(t *testing.T) {
	c := newCache(CacheConfig{MaxEntries: 2, MaxTTL: time.Hour}, time.Now)
	a := answerOf(zone(dnsmessage.Question{Name: dnsmessage.MustNewName("dual.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}))
	for _, n := range []string{"a.", "b.", "c."} {
		c.store(key{name: n, qtype: dnsmessage.TypeA}, a)
	}
	if c.len() != 2 {
		t.Fatalf("LRU bound: %d", c.len())
	}
	if f, _ := c.lookup(key{name: "a.", qtype: dnsmessage.TypeA}); f != nil {
		t.Fatal("oldest entry must be evicted")
	}
	c.store(key{name: "x.", qtype: dnsmessage.TypeA}, &answer{rcode: dnsmessage.RCodeServerFailure})
	if f, _ := c.lookup(key{name: "x.", qtype: dnsmessage.TypeA}); f != nil {
		t.Fatal("SERVFAIL must never be cached")
	}
	c.flush()
	if c.len() != 0 {
		t.Fatal("flush")
	}
}

func TestTTLClamps(t *testing.T) {
	c := newCache(CacheConfig{MinTTL: 600 * time.Second, MaxTTL: time.Hour, NegativeTTL: 10 * time.Second}, time.Now)
	pos := answerOf(zone(dnsmessage.Question{Name: dnsmessage.MustNewName("dual.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}))
	if d, _ := c.ttlOf(pos); d != 600*time.Second {
		t.Errorf("minTTL raises 300 -> 600, got %v", d)
	}
	neg := answerOf(zone(dnsmessage.Question{Name: dnsmessage.MustNewName("nope.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}))
	if d, _ := c.ttlOf(neg); d != 10*time.Second {
		t.Errorf("negativeTTL caps 60 -> 10, got %v", d)
	}
	if _, ok := c.ttlOf(&answer{rcode: dnsmessage.RCodeNameError}); ok {
		t.Error("NXDOMAIN without SOA must not be cached")
	}
}

func TestPolicyRegistry(t *testing.T) {
	if Policy("nope") != nil || Policy(PolicyOnlyIfNoA) == nil {
		t.Fatal("registry")
	}
	if got := PolicyNames(); len(got) != 3 || got[0] != PolicyOnlyIfNoA {
		t.Fatalf("names %v", got)
	}
}

func TestFlushAndKnown(t *testing.T) {
	ex := &fakeEx{}
	r, _ := newTestResolver(t, ex)
	ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA)
	r.Flush()
	if r.CacheLen() != 0 {
		t.Fatal("flush")
	}
	ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA)
	if ex.count() != 2 {
		t.Fatalf("flushed entry must be asked again, calls %d", ex.count())
	}
	c := r.opts.Clients
	if c.Known(runnerIP) {
		t.Fatal("unregistered")
	}
	c.Set(runnerIP, Client{AAAA: PolicyPass})
	if !c.Known(runnerIP) {
		t.Fatal("registered")
	}
	c.Delete(runnerIP)
	if c.Known(runnerIP) {
		t.Fatal("deleted")
	}
}

// The upstream retry backs off once every server was tried, and stops when
// the caller gives up.
func TestRetryBackoffAndCancel(t *testing.T) {
	var slept []time.Duration
	u := &upstreams{servers: func() []string { return []string{"a:53"} }, retry: RetryConfig{Timeout: time.Second, Attempts: 3},
		ex:    &fakeEx{script: func(string, dnsmessage.Question, int) (*dnsmessage.Message, error) { return nil, errDropped }},
		sleep: func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }}
	q := dnsmessage.Question{Name: dnsmessage.MustNewName("x."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
	if _, err := u.resolve(context.Background(), q, false); err == nil || len(slept) != 2 {
		t.Fatalf("one server, 3 attempts: 2 backoffs, got %v %v", slept, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleepCtx(ctx, time.Hour); err == nil {
		t.Fatal("cancelled sleep")
	}
	if err := sleepCtx(context.Background(), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	u.servers = func() []string { return nil }
	if _, err := u.resolve(context.Background(), q, false); err == nil {
		t.Fatal("no servers: error")
	}
}

func TestRcodeAndQtypeNames(t *testing.T) {
	if rcodeName(dnsmessage.RCode(9)) != "other" || qtypeName(dnsmessage.Type(99)) != "other" || rcodeName(dnsmessage.RCodeRefused) != "REFUSED" {
		t.Fatal("label names")
	}
}

// The host's own start check (from its public address) gets an answer for
// the probe name only; anything else from the host stays REFUSED.
func TestHostProbe(t *testing.T) {
	r, _ := newTestResolver(t, &fakeEx{})
	host := netip.MustParseAddr("198.51.100.190")
	if m := ask(t, r, host, "github.com.", dnsmessage.TypeA); m.Header.RCode != dnsmessage.RCodeRefused {
		t.Fatal("no HostProbe set: refused")
	}
	r.opts.HostProbe = func(ip netip.Addr) bool { return ip == host }
	if m := ask(t, r, host, "github.com.", dnsmessage.TypeA); m.Header.RCode == dnsmessage.RCodeRefused {
		t.Fatal("host probe refused")
	}
	for _, c := range []struct {
		src  netip.Addr
		name string
		qt   dnsmessage.Type
	}{{host, "dual.example.", dnsmessage.TypeA}, {host, "github.com.", dnsmessage.TypeAAAA}, {netip.MustParseAddr("203.0.113.9"), "github.com.", dnsmessage.TypeA}} {
		if m := ask(t, r, c.src, c.name, c.qt); m.Header.RCode != dnsmessage.RCodeRefused {
			t.Errorf("%v %s %v: want REFUSED", c.src, c.name, c.qt)
		}
	}
}
