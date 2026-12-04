package metrics

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bigbadbyte/runbox/internal/dnsfwd"
)

// dnsStatsDescs are the forwarder statistics of rfc GHA-020 (next to the
// GHA-018 series in dns.go).
type dnsStatsDescs struct {
	queryDur, listening, startTime, upInfo, upChanges, inflight *prometheus.Desc
	tcp, truncated, evictions, capacity, dropped                *prometheus.Desc
}

func newDNSStatsDescs() dnsStatsDescs {
	d := func(name, help string, labels ...string) *prometheus.Desc {
		return prometheus.NewDesc(prometheus.BuildFQName(ns, "dns", name), help, labels, nil)
	}
	return dnsStatsDescs{
		queryDur: d("query_duration_seconds", "Time from receiving a runner's query to answering it (what the runner waits for), by where the answer came from: cache, upstream, stale (expired entry, upstreams failing), error (SERVFAIL etc.).",
			pl("source")...),
		listening: d("listening", "1 while the forwarder is bound (addr: where), 0 while it waits for the daemon to announce the address (dns.listen: auto).", "addr"),
		startTime: d("start_time_seconds", "When the forwarder process started (unix time; restarts reset its counters)."),
		upInfo:    d("upstream_info", "1 per upstream DNS server currently in use (dns.upstreams resolved; host = the host's resolvers).", "upstream"),
		upChanges: d("upstream_changes_total", "Times the upstream set changed (the host's resolvers changed; the cache was flushed)."),
		inflight:  d("upstream_inflight", "Upstream lookups in flight right now (after merging identical queries)."),
		tcp:       d("tcp_queries_total", "Queries received over TCP."),
		truncated: d("truncated_total", "UDP replies too large for the client, sent truncated (the client retries over TCP)."),
		evictions: d("cache_evictions_total", "Unexpired cache entries pushed out because the cache was full (raise dns.cache.maxEntries if this grows)."),
		capacity:  d("cache_capacity", "Cache size bound (dns.cache.maxEntries)."),
		dropped:   d("dropped_total", "Queries that got no answer at all: overload (too many in flight; the client retries), malformed.", "reason"),
	}
}

func (s dnsStatsDescs) describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{s.queryDur, s.listening, s.startTime, s.upInfo, s.upChanges, s.inflight,
		s.tcp, s.truncated, s.evictions, s.capacity, s.dropped} {
		ch <- d
	}
}

// collect emits the GHA-020 statistics of snapshot sn.
func (s dnsStatsDescs) collect(ch chan<- prometheus.Metric, sn dnsfwd.Snapshot) {
	gauge := func(d *prometheus.Desc, v float64, l ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, l...)
	}
	counter := func(d *prometheus.Desc, v int64, l ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, float64(v), l...)
	}
	if sn.Listening != "" {
		gauge(s.listening, 1, sn.Listening)
	} else {
		gauge(s.listening, 0, "")
	}
	if sn.StartTime > 0 {
		gauge(s.startTime, sn.StartTime)
	}
	for _, u := range sn.UpstreamSet {
		gauge(s.upInfo, 1, u)
	}
	counter(s.upChanges, sn.UpstreamChanges)
	gauge(s.inflight, float64(sn.UpstreamInflight))
	counter(s.tcp, sn.TCPQueries)
	counter(s.truncated, sn.Truncated)
	counter(s.evictions, sn.CacheEvictions)
	if sn.CacheCapacity > 0 {
		gauge(s.capacity, float64(sn.CacheCapacity))
	}
	for r, n := range sn.Dropped {
		counter(s.dropped, n, r)
	}
	for _, p := range sn.Profiles {
		id := ProfileID{Profile: p.Profile, ScaleSet: p.ScaleSet, Driver: p.Driver}
		for _, h := range p.Durations {
			ch <- prometheus.MustNewConstHistogram(s.queryDur, uint64(h.Count), h.Sum, cumulative(dnsfwd.QueryBuckets, h.Buckets), id.values(h.Source)...)
		}
	}
}

// cumulative maps bucket bounds to counts (short count slices are padded).
func cumulative(bounds []float64, counts []int64) map[float64]uint64 {
	out := make(map[float64]uint64, len(bounds))
	for i, b := range bounds {
		if i < len(counts) {
			out[b] = uint64(counts[i])
		}
	}
	return out
}
