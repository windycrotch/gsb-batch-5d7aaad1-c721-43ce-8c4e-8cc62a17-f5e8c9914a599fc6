package dnsfwd

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// fakeEx is a scripted upstream: per (server, name, type) a behaviour.
type fakeEx struct {
	mu    sync.Mutex
	calls []string // "server name type"
	// script returns the reply (or error) for one attempt; nil = default zone
	script func(server string, q dnsmessage.Question, n int) (*dnsmessage.Message, error)
	delay  time.Duration
	n      map[string]int
}

func (f *fakeEx) Exchange(ctx context.Context, server string, q dnsmessage.Question, do bool) (*dnsmessage.Message, error) {
	f.mu.Lock()
	k := server + " " + strings.ToLower(q.Name.String()) + " " + q.Type.String()
	f.calls = append(f.calls, k)
	if f.n == nil {
		f.n = map[string]int{}
	}
	f.n[k]++
	n := f.n[k]
	f.mu.Unlock()
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.script != nil {
		if m, err := f.script(server, q, n); m != nil || err != nil {
			return m, err
		}
	}
	return zone(q), nil
}

func (f *fakeEx) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// zone is the default fake zone:
//
//	dual.example.   A 192.0.2.1, AAAA 2001:db8::1 (TTL 300)
//	v6only.example. AAAA 2001:db8::2 only
//	cname.example.  CNAME dual.example.
//	svc.example.    HTTPS 1 . ipv4hint, ipv6hint
//	anything else   NXDOMAIN with SOA (min 60)
func zone(q dnsmessage.Question) *dnsmessage.Message {
	m := &dnsmessage.Message{Header: dnsmessage.Header{Response: true, RecursionAvailable: true}, Questions: []dnsmessage.Question{q}}
	name := strings.ToLower(q.Name.String())
	h := func(t dnsmessage.Type) dnsmessage.ResourceHeader {
		return dnsmessage.ResourceHeader{Name: q.Name, Type: t, Class: dnsmessage.ClassINET, TTL: 300}
	}
	a := dnsmessage.Resource{Header: h(dnsmessage.TypeA), Body: &dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}}}
	aaaa := func(last byte) dnsmessage.Resource {
		return dnsmessage.Resource{Header: h(dnsmessage.TypeAAAA), Body: &dnsmessage.AAAAResource{AAAA: [16]byte{0x20, 0x01, 0x0d, 0xb8, 15: last}}}
	}
	switch {
	case name == "dual.example." && q.Type == dnsmessage.TypeA:
		m.Answers = []dnsmessage.Resource{a}
	case name == "dual.example." && q.Type == dnsmessage.TypeAAAA:
		m.Answers = []dnsmessage.Resource{aaaa(1)}
	case name == "v6only.example." && q.Type == dnsmessage.TypeAAAA:
		m.Answers = []dnsmessage.Resource{aaaa(2)}
	case name == "cname.example.":
		cn := dnsmessage.Resource{Header: h(dnsmessage.TypeCNAME), Body: &dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName("dual.example.")}}
		m.Answers = []dnsmessage.Resource{cn}
		if q.Type == dnsmessage.TypeA {
			a.Header.Name = dnsmessage.MustNewName("dual.example.")
			m.Answers = append(m.Answers, a)
		} else if q.Type == dnsmessage.TypeAAAA {
			x := aaaa(1)
			x.Header.Name = dnsmessage.MustNewName("dual.example.")
			m.Answers = append(m.Answers, x)
		}
	case name == "svc.example." && q.Type == dnsmessage.TypeHTTPS:
		r := dnsmessage.HTTPSResource{SVCBResource: dnsmessage.SVCBResource{Priority: 1, Target: dnsmessage.MustNewName(".")}}
		r.SetParam(dnsmessage.SVCParamIPv4Hint, []byte{192, 0, 2, 1})
		r.SetParam(dnsmessage.SVCParamIPv6Hint, []byte{0x20, 0x01, 0x0d, 0xb8, 15: 1})
		m.Answers = []dnsmessage.Resource{{Header: h(dnsmessage.TypeHTTPS), Body: &r}}
	case name == "dual.example." || name == "v6only.example." || name == "svc.example.":
		m.Authorities = []dnsmessage.Resource{soa(q.Name)} // NODATA
	default:
		m.Header.RCode = dnsmessage.RCodeNameError
		m.Authorities = []dnsmessage.Resource{soa(dnsmessage.MustNewName("example."))}
	}
	return m
}

func soa(n dnsmessage.Name) dnsmessage.Resource {
	return dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: n, Type: dnsmessage.TypeSOA, Class: dnsmessage.ClassINET, TTL: 3600},
		Body: &dnsmessage.SOAResource{NS: dnsmessage.MustNewName("ns.example."), MBox: dnsmessage.MustNewName("h.example."), MinTTL: 60}}
}

func servfail(q dnsmessage.Question) *dnsmessage.Message {
	return &dnsmessage.Message{Header: dnsmessage.Header{Response: true, RCode: dnsmessage.RCodeServerFailure}, Questions: []dnsmessage.Question{q}}
}

var errDropped = errors.New("dropped")

// clock is a settable test clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

var runnerIP = netip.MustParseAddr("10.213.0.5")

func newTestResolver(t *testing.T, ex *fakeEx, servers ...string) (*Resolver, *clock) {
	t.Helper()
	if len(servers) == 0 {
		servers = []string{"192.0.2.53:53", "192.0.2.54:53"}
	}
	clk := &clock{t: time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)}
	r := NewResolver(Options{
		Admit:   netip.MustParsePrefix("10.213.0.0/24").Contains,
		Servers: func() []string { return servers },
		Retry:   RetryConfig{Timeout: 200 * time.Millisecond, Attempts: 3},
		Cache:   CacheConfig{MaxEntries: 100, MaxTTL: time.Hour, NegativeTTL: 5 * time.Minute, ServeStale: time.Hour},
		Clients: NewClients(Client{Profile: "root", ScaleSet: "ci", Driver: "github", AAAA: PolicyOnlyIfNoA}),
		Ex:      ex,
		Now:     clk.now,
	})
	r.up.sleep = func(context.Context, time.Duration) error { return nil }
	return r, clk
}

// ask sends one query from src and parses the reply.
func ask(t *testing.T, r *Resolver, src netip.Addr, name string, qt dnsmessage.Type) *dnsmessage.Message {
	t.Helper()
	b := clientQuery(t, name, qt, 4096)
	out := r.Handle(context.Background(), src, b, true)
	if out == nil {
		t.Fatal("no reply")
	}
	var m dnsmessage.Message
	if err := m.Unpack(out); err != nil {
		t.Fatalf("bad reply: %v", err)
	}
	if m.Header.ID != 0x4242 || !m.Header.Response {
		t.Fatalf("reply header %+v", m.Header)
	}
	return &m
}

func clientQuery(t *testing.T, name string, qt dnsmessage.Type, udp int) []byte {
	t.Helper()
	m := dnsmessage.Message{Header: dnsmessage.Header{ID: 0x4242, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(name), Type: qt, Class: dnsmessage.ClassINET}}}
	if udp > 0 {
		var h dnsmessage.ResourceHeader
		_ = h.SetEDNS0(udp, dnsmessage.RCodeSuccess, false)
		m.Additionals = []dnsmessage.Resource{{Header: h, Body: &dnsmessage.OPTResource{}}}
	}
	b, err := m.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func types(m *dnsmessage.Message) []dnsmessage.Type {
	var out []dnsmessage.Type
	for _, r := range m.Answers {
		out = append(out, r.Header.Type)
	}
	return out
}
