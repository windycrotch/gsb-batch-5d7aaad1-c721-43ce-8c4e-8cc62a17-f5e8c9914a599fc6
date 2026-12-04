package metrics

import (
	"context"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// RegistryCacheStats fetches the registry cache's counters (its control socket
// /stats). Implemented by regcache.Client.
type RegistryCacheStats interface {
	Stats(ctx context.Context) (map[string]int64, error)
}

// registryCacheCollector turns the registry cache's /stats into Prometheus series on each
// scrape (rfc GHA-007), so one /metrics covers daemon and registry cache.
type registryCacheCollector struct {
	src     RegistryCacheStats
	up      *prometheus.Desc
	counter map[string]*prometheus.Desc
	gauge   map[string]*prometheus.Desc

	byReason, bytesByReason, ruleBytes *prometheus.Desc
}

// NewRegistryCacheCollector returns a collector for the "registry_cache" segment.
func NewRegistryCacheCollector(src RegistryCacheStats) prometheus.Collector {
	d := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc(prometheus.BuildFQName(ns, "registry_cache", name), help, nil, nil)
	}
	return &registryCacheCollector{
		src: src,
		up:  d("up", "1 if the registry cache's control socket answered this scrape."),
		counter: map[string]*prometheus.Desc{
			"manifestHits":   d("manifest_hits_total", "Manifests served from cache (after the upstream access check)."),
			"manifestMisses": d("manifest_misses_total", "Manifests fetched from upstream."),
			"blobHits":       d("blob_hits_total", "Layers/blobs served from cache."),
			"blobMisses":     d("blob_misses_total", "Layers/blobs fetched from upstream."),
			"bytesFromCache": d("bytes_served_total", "Bytes served to runners from cache."),
			"bytesUpstream":  d("upstream_bytes_total", "Bytes fetched from upstream registries."),
			"refused":        d("refused_total", "Requests refused because upstream refused this runner (401/403/404) or failed."),
			"unknownRunner":  d("unknown_runner_total", "Requests with an unknown runner token."),
			"upstreamHEAD":   d("upstream_head_total", "Upstream manifest checks (HEAD)."),
			"upstreamGET":    d("upstream_get_total", "Upstream fetches (GET)."),
			"notStored":      d("not_stored_total", "Objects passed through without caching (cap reached or digest mismatch)."),
			"staleServed":    d("stale_served_total", "Cached manifests served while the upstream registry was unreachable."),
			"evicted":        d("evicted_total", "Objects removed by the sweeper (all reasons; per reason: evicted_by_reason_total)."),
			"evictedBytes":   d("evicted_bytes_total", "Bytes removed by the sweeper (all reasons)."),
		},
		gauge: map[string]*prometheus.Desc{
			"runners":       d("runners", "Runner tokens registered with the registry cache."),
			"objects":       d("objects", "Objects in the cache."),
			"usedBytes":     d("used_bytes", "Bytes stored in the cache."),
			"reservedBytes": d("reserved_bytes", "Bytes held by in-flight downloads."),
			"limitBytes":    d("limit_bytes", "Cache size limit."),
			"pinnedBytes":   d("pinned_bytes", "Bytes held by pinned images (never evicted; rfc GHA-010)."),
			"listening":     d("listening", "1 while the registry cache's runner API is bound, 0 while it waits for the daemon to announce the address (registryCache.listen: auto, rfc GHA-020)."),
		},
		byReason:      prometheus.NewDesc(prometheus.BuildFQName(ns, "registry_cache", "evicted_by_reason_total"), "Objects removed by the sweeper, by reason: ttl (image past its maxAge since last use), full (above highWater), orphan (referenced by no cached image).", []string{"reason"}, nil),
		bytesByReason: prometheus.NewDesc(prometheus.BuildFQName(ns, "registry_cache", "evicted_bytes_by_reason_total"), "Bytes removed by the sweeper, by reason.", []string{"reason"}, nil),
		ruleBytes:     prometheus.NewDesc(prometheus.BuildFQName(ns, "registry_cache", "rule_bytes"), "Bytes held per rule (rfc GHA-010; \"default\" = no rule matched; an object shared by several images counts for its strongest rule), as of the last sweep.", []string{"rule"}, nil),
	}
}

func (c *registryCacheCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.up
	ch <- c.byReason
	ch <- c.bytesByReason
	ch <- c.ruleBytes
	for _, d := range c.counter {
		ch <- d
	}
	for _, d := range c.gauge {
		ch <- d
	}
}

func (c *registryCacheCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	m, err := c.src.Stats(ctx)
	if err != nil {
		ch <- prometheus.MustNewConstMetric(c.up, prometheus.GaugeValue, 0)
		return
	}
	ch <- prometheus.MustNewConstMetric(c.up, prometheus.GaugeValue, 1)
	for k, d := range c.counter {
		if v, ok := m[k]; ok {
			ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, float64(v))
		}
	}
	for k, d := range c.gauge {
		if v, ok := m[k]; ok {
			ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, float64(v))
		}
	}
	for k, v := range m {
		switch {
		case strings.HasPrefix(k, "evicted:"):
			ch <- prometheus.MustNewConstMetric(c.byReason, prometheus.CounterValue, float64(v), strings.TrimPrefix(k, "evicted:"))
		case strings.HasPrefix(k, "evictedBytes:"):
			ch <- prometheus.MustNewConstMetric(c.bytesByReason, prometheus.CounterValue, float64(v), strings.TrimPrefix(k, "evictedBytes:"))
		case strings.HasPrefix(k, "ruleBytes:"):
			ch <- prometheus.MustNewConstMetric(c.ruleBytes, prometheus.GaugeValue, float64(v), strings.TrimPrefix(k, "ruleBytes:"))
		}
	}
}
