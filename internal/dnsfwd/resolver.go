package dnsfwd

import (
	"context"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Options configure a Resolver.
type Options struct {
	Admit func(netip.Addr) bool // sources on the runner subnet; others are REFUSED
	// HostProbe admits the host itself (any of its addresses) for ProbeName
	// only: the daemon's start check (nil = no probe from the host).
	HostProbe func(netip.Addr) bool
	Servers   func() []string // upstream "ip:port" list (re-read per query; "host" tracks resolv.conf)
	Retry     RetryConfig
	Cache     CacheConfig
	Clients   *Clients
	Ex        Exchanger // nil = PlainDNS
	Stats     *Stats    // nil = a fresh one
	Now       func() time.Time
	// QueryTimeout bounds one client query end to end (default 4s, below
	// glibc's 5 s stub timeout).
	QueryTimeout time.Duration
}

// Resolver answers runner queries (one per forwarder process).
type Resolver struct {
	opts  Options
	cache *cache
	up    *upstreams
	stats *Stats

	mu     sync.Mutex
	flight map[key]*call
}

// call is an in-flight upstream lookup shared by identical queries.
type call struct {
	done chan struct{}
	a    *answer
	err  error
}

// NewResolver builds a Resolver.
func NewResolver(o Options) *Resolver {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Stats == nil {
		o.Stats = NewStats()
	}
	if o.QueryTimeout <= 0 {
		o.QueryTimeout = 4 * time.Second
	}
	if o.Ex == nil {
		o.Ex = &PlainDNS{OnRetry: func(s string) { o.Stats.Upstream(s, ResultTruncated, 0) }}
	}
	if o.Clients == nil {
		o.Clients = NewClients(Client{AAAA: PolicyOnlyIfNoA})
	}
	r := &Resolver{opts: o, cache: newCache(o.Cache, o.Now), stats: o.Stats, flight: map[key]*call{}}
	r.cache.onEvict = o.Stats.evicted
	r.up = &upstreams{servers: o.Servers, ex: o.Ex, retry: o.Retry, obs: o.Stats, sleep: sleepCtx}
	return r
}

// Stats returns the counters (control socket /stats).
func (r *Resolver) Stats() *Stats { return r.stats }

// CacheLen is the number of cache entries.
func (r *Resolver) CacheLen() int { return r.cache.len() }

// CacheCapacity is the cache's entry bound.
func (r *Resolver) CacheCapacity() int { return r.cache.capacity() }

// Flush empties the cache (the upstream set changed).
func (r *Resolver) Flush() { r.cache.flush() }

// Handle answers one client message from src; nil = send nothing.
func (r *Resolver) Handle(ctx context.Context, src netip.Addr, b []byte, udp bool) []byte {
	src = src.Unmap()
	if !r.opts.Admit(src) && !r.hostProbe(src, b) {
		r.stats.refusedSource.Add(1)
		q, _ := parseQuery(b)
		return rcodeReply(q, dnsmessage.RCodeRefused)
	}
	start := time.Now()
	if !udp {
		r.stats.tcpQueries.Add(1)
	}
	q, err := parseQuery(b)
	if err != nil {
		r.stats.Dropped(DropMalformed)
		if q.id == 0 && q.q.Name.Length == 0 && len(b) < 12 {
			return nil // not even a header: drop
		}
		return rcodeReply(q, dnsmessage.RCodeFormatError)
	}
	cl, known := r.opts.Clients.Lookup(src)
	if !known {
		r.stats.unknownClients.Add(1)
	}
	if q.opcode != 0 {
		return r.finish(cl, q, outcome{a: &answer{rcode: dnsmessage.RCodeNotImplemented}, source: SourceError}, udp, start)
	}
	ctx, cancel := context.WithTimeout(ctx, r.opts.QueryTimeout)
	defer cancel()
	a, source := r.answerFor(ctx, cl, q)
	return r.finish(cl, q, outcome{a: a, source: source}, udp, start)
}

// ProbeName is the only name the host itself may ask (the daemon's check).
const ProbeName = "github.com."

// hostProbe: an A query for ProbeName from one of the host's own addresses.
func (r *Resolver) hostProbe(src netip.Addr, b []byte) bool {
	if r.opts.HostProbe == nil || !r.opts.HostProbe(src) {
		return false
	}
	q, err := parseQuery(b)
	return err == nil && q.q.Type == dnsmessage.TypeA && strings.EqualFold(q.q.Name.String(), ProbeName)
}

// answerFor resolves q (cache, coalesced upstream, stale) and applies the
// client's AAAA policy.
func (r *Resolver) answerFor(ctx context.Context, cl Client, q query) (*answer, string) {
	if q.q.Type == dnsmessage.TypeALL {
		return &answer{rcode: dnsmessage.RCodeNotImplemented}, SourceError // RFC 8482: no ANY
	}
	a, source := r.lookup(ctx, cl, q.q, q.do)
	pol := Policy(cl.AAAA)
	if pol == nil {
		pol = onlyIfNoA{}
	}
	hasA := func(ctx context.Context) (bool, error) {
		aq := dnsmessage.Question{Name: q.q.Name, Type: dnsmessage.TypeA, Class: q.q.Class}
		x, _ := r.lookup(ctx, cl, aq, false) // counted as the client's cache hit/miss, not as a query
		if x.rcode != dnsmessage.RCodeSuccess && x.rcode != dnsmessage.RCodeNameError {
			return false, errLookup
		}
		return hasType(x.answers, dnsmessage.TypeA), nil
	}
	out, filtered := pol.Filter(ctx, q.q, a, hasA)
	if filtered {
		r.stats.count(cl, func(p *profileStats) { p.aaaaFiltered.Add(1) })
	}
	if out.rcode == dnsmessage.RCodeServerFailure {
		source = SourceError
	}
	return out, source
}

type lookupError struct{}

func (lookupError) Error() string { return "A lookup failed" }

var errLookup error = lookupError{}

// lookup returns the answer for (q, do): fresh from cache, else one shared
// upstream query, else a stale entry, else SERVFAIL.
func (r *Resolver) lookup(ctx context.Context, cl Client, q dnsmessage.Question, do bool) (*answer, string) {
	k := keyOf(q, do)
	fresh, stale := r.cache.lookup(k)
	if fresh != nil {
		r.stats.count(cl, func(p *profileStats) { p.hits.Add(1) })
		return fresh, SourceCache
	}
	r.stats.count(cl, func(p *profileStats) { p.misses.Add(1) })
	a, err := r.coalesced(ctx, k, q, do)
	if err == nil {
		return a, SourceUpstream
	}
	if stale != nil {
		r.stats.count(cl, func(p *profileStats) { p.stale.Add(1) })
		return stale, SourceStale
	}
	return &answer{rcode: dnsmessage.RCodeServerFailure}, SourceError
}

// coalesced runs one upstream lookup per key at a time; concurrent callers
// wait for it. The upstream query runs detached from any one caller's
// context (bounded by the retry config), so a client giving up doesn't fail
// the others.
func (r *Resolver) coalesced(ctx context.Context, k key, q dnsmessage.Question, do bool) (*answer, error) {
	r.mu.Lock()
	c, ok := r.flight[k]
	if !ok {
		c = &call{done: make(chan struct{})}
		r.flight[k] = c
		go r.run(k, c, q, do)
	} else {
		r.stats.coalesced.Add(1)
	}
	r.mu.Unlock()
	select {
	case <-c.done:
		if c.err != nil {
			return nil, c.err
		}
		// own copy: packing writes into resource headers (shared otherwise)
		return c.a.withTTL(func(t uint32) uint32 { return t }), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *Resolver) run(k key, c *call, q dnsmessage.Question, do bool) {
	budget := time.Duration(max(1, r.opts.Retry.Attempts))*r.opts.Retry.Timeout + time.Second
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	r.stats.inflight.Add(1)
	c.a, c.err = r.up.resolve(ctx, q, do)
	r.stats.inflight.Add(-1)
	if c.err == nil {
		r.cache.store(k, c.a)
	}
	r.mu.Lock()
	delete(r.flight, k)
	r.mu.Unlock()
	close(c.done)
}

// outcome is the answer to send and where it came from (metrics).
type outcome struct {
	a      *answer
	source string
}

// finish counts the query (type, rcode, duration by source) and packs the reply.
func (r *Resolver) finish(cl Client, q query, o outcome, udp bool, start time.Time) []byte {
	r.stats.query(cl, q.q.Type, o.a.rcode)
	b, err := reply(q, o.a, udp)
	if err != nil {
		b = rcodeReply(q, dnsmessage.RCodeServerFailure)
	} else if udp && isTruncated(b) {
		r.stats.truncated.Add(1)
	}
	r.stats.answered(cl, o.source, time.Since(start))
	return b
}

// isTruncated: the TC bit of a packed reply.
func isTruncated(b []byte) bool { return len(b) > 2 && b[2]&0x02 != 0 }
