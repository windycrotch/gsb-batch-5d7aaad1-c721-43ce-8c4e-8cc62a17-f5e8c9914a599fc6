package dnsfwd

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// qtypes are the query types counted by name; the rest are "other"
// (bounded label cardinality).
var qtypes = map[dnsmessage.Type]string{
	dnsmessage.TypeA: "A", dnsmessage.TypeAAAA: "AAAA", dnsmessage.TypeCNAME: "CNAME",
	dnsmessage.TypeHTTPS: "HTTPS", dnsmessage.TypeMX: "MX", dnsmessage.TypePTR: "PTR",
	dnsmessage.TypeSRV: "SRV", dnsmessage.TypeTXT: "TXT", dnsmessage.TypeSVCB: "SVCB",
}

var rcodes = map[dnsmessage.RCode]string{
	dnsmessage.RCodeSuccess: "NOERROR", dnsmessage.RCodeNameError: "NXDOMAIN", dnsmessage.RCodeServerFailure: "SERVFAIL",
	dnsmessage.RCodeRefused: "REFUSED", dnsmessage.RCodeFormatError: "FORMERR", dnsmessage.RCodeNotImplemented: "NOTIMP",
}

func qtypeName(t dnsmessage.Type) string {
	if n, ok := qtypes[t]; ok {
		return n
	}
	return "other"
}

func rcodeName(c dnsmessage.RCode) string {
	if n, ok := rcodes[c]; ok {
		return n
	}
	return "other"
}

// Where an answer came from (query duration label "source").
const (
	SourceCache    = "cache"
	SourceUpstream = "upstream"
	SourceStale    = "stale"
	SourceError    = "error" // SERVFAIL / refused / not implemented
)

// Why a query got no answer at all (dropped_total label "reason").
const (
	DropOverload  = "overload"  // too many queries in flight
	DropMalformed = "malformed" // not a DNS message
)

// QueryBuckets are the query duration histogram bounds (seconds): the time
// a runner waits for an answer.
var QueryBuckets = []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 4}

// hist is a cumulative histogram.
type hist struct {
	sum     float64
	count   int64
	buckets []int64
}

func (h *hist) observe(bounds []float64, v float64) {
	if h.buckets == nil {
		h.buckets = make([]int64, len(bounds))
	}
	h.sum += v
	h.count++
	for i, b := range bounds {
		if v <= b {
			h.buckets[i]++
		}
	}
}

// profileStats are the counters of one runner config.
type profileStats struct {
	hits, misses, stale, aaaaFiltered atomic.Int64

	mu      sync.Mutex
	queries map[[2]string]int64 // {qtype, rcode}
	dur     map[string]*hist    // source -> query duration
}

// upstreamStats are the counters of one upstream server.
type upstreamStats struct {
	mu      sync.Mutex
	results map[string]int64
	durSum  float64 // seconds, successful attempts
	durN    int64
	buckets []int64 // cumulative counts per durBuckets
}

// DurBuckets are the upstream latency histogram bounds (seconds).
var DurBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 4}

// Stats are the forwarder's counters, exported on the control socket.
type Stats struct {
	counters
	service

	mu       sync.Mutex
	profiles map[Client]*profileStats // key: Client with AAAA cleared
	servers  map[string]*upstreamStats
}

// counters are the forwarder-wide event counters.
type counters struct {
	refusedSource, unknownClients, coalesced atomic.Int64
	tcpQueries, truncated, evictions         atomic.Int64
	inflight                                 atomic.Int64 // upstream lookups after coalescing
	upstreamChanges                          atomic.Int64
	dropped                                  sync.Map // reason -> *atomic.Int64
}

// service is the forwarder's state: start, address, upstream set.
type service struct {
	started   time.Time
	lmu       sync.Mutex
	listening string   // "" = not bound
	upstreams []string // current set
}

// NewStats returns zeroed counters.
func NewStats() *Stats {
	return &Stats{profiles: map[Client]*profileStats{}, servers: map[string]*upstreamStats{}, service: service{started: time.Now()}}
}

func (s *Stats) profile(cl Client) *profileStats {
	cl.AAAA = ""
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.profiles[cl]
	if !ok {
		p = &profileStats{queries: map[[2]string]int64{}, dur: map[string]*hist{}}
		s.profiles[cl] = p
	}
	return p
}

func (s *Stats) count(cl Client, f func(*profileStats)) { f(s.profile(cl)) }

func (s *Stats) query(cl Client, t dnsmessage.Type, rc dnsmessage.RCode) {
	p := s.profile(cl)
	p.mu.Lock()
	p.queries[[2]string{qtypeName(t), rcodeName(rc)}]++
	p.mu.Unlock()
}

// answered records how long a query took and where its answer came from.
func (s *Stats) answered(cl Client, source string, d time.Duration) {
	p := s.profile(cl)
	p.mu.Lock()
	h := p.dur[source]
	if h == nil {
		h = &hist{}
		p.dur[source] = h
	}
	h.observe(QueryBuckets, d.Seconds())
	p.mu.Unlock()
}

// Dropped counts a query that got no answer (reason: DropOverload, DropMalformed).
func (s *Stats) Dropped(reason string) {
	v, _ := s.dropped.LoadOrStore(reason, new(atomic.Int64))
	v.(*atomic.Int64).Add(1)
}

func (s *Stats) evicted() { s.evictions.Add(1) }

// SetListening records the bound address ("" = not listening).
func (s *Stats) SetListening(addr string) {
	s.lmu.Lock()
	s.listening = addr
	s.lmu.Unlock()
}

// SetUpstreams records the current upstream set.
func (s *Stats) SetUpstreams(servers []string) {
	s.lmu.Lock()
	s.upstreams = append([]string{}, servers...)
	s.lmu.Unlock()
}

// UpstreamsChanged records a new upstream set (the cache was flushed).
func (s *Stats) UpstreamsChanged(servers []string) {
	s.upstreamChanges.Add(1)
	s.SetUpstreams(servers)
}

// Upstream implements Observer.
func (s *Stats) Upstream(server, result string, d time.Duration) {
	s.mu.Lock()
	u, ok := s.servers[server]
	if !ok {
		u = &upstreamStats{results: map[string]int64{}, buckets: make([]int64, len(DurBuckets))}
		s.servers[server] = u
	}
	s.mu.Unlock()
	u.mu.Lock()
	defer u.mu.Unlock()
	u.results[result]++
	if result != ResultOK {
		return
	}
	sec := d.Seconds()
	u.durSum += sec
	u.durN++
	for i, b := range DurBuckets {
		if sec <= b {
			u.buckets[i]++
		}
	}
}

// Snapshot is the JSON form of Stats (control socket GET /stats).
type Snapshot struct {
	Up bool `json:"up"`
	ServiceSnapshot
	TrafficSnapshot
	CacheSnapshot
	Profiles  []ProfileSnapshot  `json:"profiles"`
	Upstreams []UpstreamSnapshot `json:"upstreams"`
}

// ServiceSnapshot: the forwarder's state (start, address, upstreams).
type ServiceSnapshot struct {
	StartTime        float64  `json:"startTime"` // unix seconds
	Listening        string   `json:"listening"` // "" = not bound
	UpstreamSet      []string `json:"upstreamSet"`
	UpstreamChanges  int64    `json:"upstreamChanges"`
	UpstreamInflight int64    `json:"upstreamInflight"`
}

// TrafficSnapshot: who asked and what could not be answered normally.
type TrafficSnapshot struct {
	Clients        int              `json:"clients"`
	SilentClients  int              `json:"silentClients"` // registered > 60s, never asked
	RefusedSource  int64            `json:"refusedSource"`
	UnknownClients int64            `json:"unknownClients"`
	Coalesced      int64            `json:"coalesced"`
	TCPQueries     int64            `json:"tcpQueries"`
	Truncated      int64            `json:"truncated"`
	Dropped        map[string]int64 `json:"dropped"`
}

// CacheSnapshot: cache size and churn.
type CacheSnapshot struct {
	CacheEntries   int   `json:"cacheEntries"`
	CacheCapacity  int   `json:"cacheCapacity"`
	CacheEvictions int64 `json:"cacheEvictions"`
}

// ProfileSnapshot are one runner config's counters.
type ProfileSnapshot struct {
	Client
	CacheHits    int64          `json:"cacheHits"`
	CacheMisses  int64          `json:"cacheMisses"`
	StaleServed  int64          `json:"staleServed"`
	AAAAFiltered int64          `json:"aaaaFiltered"`
	Queries      []QueryCount   `json:"queries"`
	Durations    []DurationHist `json:"durations"`
}

// DurationHist is the query duration histogram of one answer source.
type DurationHist struct {
	Source  string  `json:"source"`
	Sum     float64 `json:"sum"`
	Count   int64   `json:"count"`
	Buckets []int64 `json:"buckets"` // cumulative, per QueryBuckets
}

// QueryCount is the number of queries of one type answered with one rcode.
type QueryCount struct {
	QType string `json:"qtype"`
	RCode string `json:"rcode"`
	N     int64  `json:"n"`
}

// UpstreamSnapshot are one upstream server's counters.
type UpstreamSnapshot struct {
	Server   string           `json:"server"`
	Results  map[string]int64 `json:"results"`
	DurSum   float64          `json:"durSum"`
	DurCount int64            `json:"durCount"`
	Buckets  []int64          `json:"buckets"` // cumulative, per DurBuckets
}

// Snapshot copies the counters (sorted, for stable output).
func (s *Stats) Snapshot() Snapshot {
	out := Snapshot{Up: true}
	out.RefusedSource, out.UnknownClients, out.Coalesced = s.refusedSource.Load(), s.unknownClients.Load(), s.coalesced.Load()
	out.TCPQueries, out.Truncated, out.Dropped = s.tcpQueries.Load(), s.truncated.Load(), map[string]int64{}
	out.StartTime, out.UpstreamChanges, out.UpstreamInflight = float64(s.started.UnixNano())/1e9, s.upstreamChanges.Load(), s.inflight.Load()
	out.CacheEvictions = s.evictions.Load()
	s.dropped.Range(func(k, v any) bool { out.Dropped[k.(string)] = v.(*atomic.Int64).Load(); return true })
	s.lmu.Lock()
	out.Listening, out.UpstreamSet = s.listening, append([]string{}, s.upstreams...)
	s.lmu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	for cl, p := range s.profiles {
		ps := ProfileSnapshot{Client: cl, CacheHits: p.hits.Load(), CacheMisses: p.misses.Load(),
			StaleServed: p.stale.Load(), AAAAFiltered: p.aaaaFiltered.Load()}
		p.mu.Lock()
		for k, n := range p.queries {
			ps.Queries = append(ps.Queries, QueryCount{QType: k[0], RCode: k[1], N: n})
		}
		for src, h := range p.dur {
			ps.Durations = append(ps.Durations, DurationHist{Source: src, Sum: h.sum, Count: h.count, Buckets: append([]int64{}, h.buckets...)})
		}
		p.mu.Unlock()
		sort.Slice(ps.Durations, func(i, j int) bool { return ps.Durations[i].Source < ps.Durations[j].Source })
		sort.Slice(ps.Queries, func(i, j int) bool {
			return ps.Queries[i].QType+ps.Queries[i].RCode < ps.Queries[j].QType+ps.Queries[j].RCode
		})
		out.Profiles = append(out.Profiles, ps)
	}
	sort.Slice(out.Profiles, func(i, j int) bool { return out.Profiles[i].Profile < out.Profiles[j].Profile })
	for name, u := range s.servers {
		u.mu.Lock()
		us := UpstreamSnapshot{Server: name, Results: map[string]int64{}, DurSum: u.durSum, DurCount: u.durN, Buckets: append([]int64{}, u.buckets...)}
		for k, v := range u.results {
			us.Results[k] = v
		}
		u.mu.Unlock()
		out.Upstreams = append(out.Upstreams, us)
	}
	sort.Slice(out.Upstreams, func(i, j int) bool { return out.Upstreams[i].Server < out.Upstreams[j].Server })
	return out
}
