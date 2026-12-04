package metrics

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bigbadbyte/runbox/internal/dnsfwd"
)

// DNSStats fetches the DNS forwarder's counters (its control socket
// /stats). Implemented by dnsfwd.ControlClient.
type DNSStats interface {
	Stats(ctx context.Context) (dnsfwd.Snapshot, error)
}

// dnsCollector turns the forwarder's /stats into Prometheus series on each
// scrape (segment "dns", rfc GHA-018). Per-profile series carry the GHA-017
// profile labels.
type dnsCollector struct {
	src DNSStats
	g   map[string]*prometheus.Desc // gauges/counters without labels
	q   *prometheus.Desc            // queries by profile, qtype, rcode
	p   map[string]*prometheus.Desc // per-profile counters
	ur  *prometheus.Desc            // upstream results
	ud  *prometheus.Desc            // upstream duration histogram
	st  dnsStatsDescs               // rfc GHA-020 statistics
}

// NewDNSCollector returns the collector for the "dns" segment.
func NewDNSCollector(src DNSStats) prometheus.Collector {
	d := func(name, help string, labels ...string) *prometheus.Desc {
		return prometheus.NewDesc(prometheus.BuildFQName(ns, "dns", name), help, labels, nil)
	}
	return &dnsCollector{
		src: src,
		g: map[string]*prometheus.Desc{
			"up":       d("up", "1 if the DNS forwarder's control socket answered this scrape."),
			"entries":  d("cache_entries", "Entries in the forwarder's cache."),
			"clients":  d("clients", "Runners registered with the forwarder."),
			"silent":   d("silent_clients", "Runners registered over 60s ago that never sent a query: they can't reach the forwarder (firewall? address?) and resolve through the fallback, if any."),
			"unknown":  d("unknown_clients_total", "Queries from runner-subnet addresses not registered (yet); answered with the root config's AAAA policy."),
			"refused":  d("refused_sources_total", "Queries refused because they came from outside the runner subnet."),
			"coalesce": d("coalesced_total", "Queries that joined an identical in-flight upstream lookup."),
		},
		q: d("queries_total", "Queries answered, by type and response code.", pl("qtype", "rcode")...),
		p: map[string]*prometheus.Desc{
			"hits":     d("cache_hits_total", "Lookups answered from the cache (including the A check of onlyIfNoA).", pl()...),
			"misses":   d("cache_misses_total", "Lookups that went upstream.", pl()...),
			"stale":    d("stale_served_total", "Answers from expired entries while every upstream failed (serveStale).", pl()...),
			"filtered": d("aaaa_filtered_total", "Answers with AAAA records or ipv6hint removed by the runner config's AAAA policy.", pl()...),
		},
		ur: d("upstream_queries_total", "Upstream attempts by server and result (ok, timeout, servfail, refused, truncated: retried over TCP, error).", "upstream", "result"),
		ud: d("upstream_duration_seconds", "Duration of successful upstream attempts.", "upstream"),
		st: newDNSStatsDescs(),
	}
}

func (c *dnsCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range c.g {
		ch <- d
	}
	for _, d := range c.p {
		ch <- d
	}
	ch <- c.q
	ch <- c.ur
	ch <- c.ud
	c.st.describe(ch)
}

func (c *dnsCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s, err := c.src.Stats(ctx)
	if err != nil {
		ch <- prometheus.MustNewConstMetric(c.g["up"], prometheus.GaugeValue, 0)
		return
	}
	gauge := func(k string, v float64) { ch <- prometheus.MustNewConstMetric(c.g[k], prometheus.GaugeValue, v) }
	counter := func(k string, v int64) {
		ch <- prometheus.MustNewConstMetric(c.g[k], prometheus.CounterValue, float64(v))
	}
	gauge("up", 1)
	gauge("entries", float64(s.CacheEntries))
	gauge("clients", float64(s.Clients))
	gauge("silent", float64(s.SilentClients))
	counter("unknown", s.UnknownClients)
	counter("refused", s.RefusedSource)
	counter("coalesce", s.Coalesced)
	for _, p := range s.Profiles {
		c.collectProfile(ch, p)
	}
	for _, u := range s.Upstreams {
		c.collectUpstream(ch, u)
	}
	c.st.collect(ch, s)
}

func (c *dnsCollector) collectProfile(ch chan<- prometheus.Metric, p dnsfwd.ProfileSnapshot) {
	id := ProfileID{Profile: p.Profile, ScaleSet: p.ScaleSet, Driver: p.Driver}
	for k, v := range map[string]int64{"hits": p.CacheHits, "misses": p.CacheMisses, "stale": p.StaleServed, "filtered": p.AAAAFiltered} {
		ch <- prometheus.MustNewConstMetric(c.p[k], prometheus.CounterValue, float64(v), id.values()...)
	}
	for _, q := range p.Queries {
		ch <- prometheus.MustNewConstMetric(c.q, prometheus.CounterValue, float64(q.N), id.values(q.QType, q.RCode)...)
	}
}

func (c *dnsCollector) collectUpstream(ch chan<- prometheus.Metric, u dnsfwd.UpstreamSnapshot) {
	for r, n := range u.Results {
		ch <- prometheus.MustNewConstMetric(c.ur, prometheus.CounterValue, float64(n), u.Server, r)
	}
	ch <- prometheus.MustNewConstHistogram(c.ud, uint64(u.DurCount), u.DurSum, cumulative(dnsfwd.DurBuckets, u.Buckets), u.Server)
}
