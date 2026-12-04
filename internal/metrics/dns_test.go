package metrics

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bigbadbyte/runbox/internal/dnsfwd"
)

type fakeDNSStats struct {
	s   dnsfwd.Snapshot
	err error
}

func (f *fakeDNSStats) Stats(context.Context) (dnsfwd.Snapshot, error) { return f.s, f.err }

func TestDNSCollector(t *testing.T) {
	src := &fakeDNSStats{s: dnsfwd.Snapshot{Up: true, CacheEntries: 12, Clients: 3, SilentClients: 1, UnknownClients: 2, RefusedSource: 4, Coalesced: 5,
		StartTime: 1762860000, Listening: "10.213.0.1:53", UpstreamSet: []string{"192.0.2.10:53", "192.0.2.11:53"}, UpstreamChanges: 1,
		UpstreamInflight: 2, TCPQueries: 6, Truncated: 1, CacheEvictions: 8, CacheCapacity: 50000, Dropped: map[string]int64{"overload": 3},
		Profiles: []dnsfwd.ProfileSnapshot{{Client: dnsfwd.Client{Profile: "root", ScaleSet: "bbb-ci", Driver: "github"},
			CacheHits: 7, CacheMisses: 3, StaleServed: 1, AAAAFiltered: 2,
			Queries:   []dnsfwd.QueryCount{{QType: "A", RCode: "NOERROR", N: 9}, {QType: "AAAA", RCode: "NOERROR", N: 4}},
			Durations: []dnsfwd.DurationHist{{Source: "cache", Sum: 0.002, Count: 7, Buckets: []int64{3, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7}}}}},
		Upstreams: []dnsfwd.UpstreamSnapshot{{Server: "192.0.2.10:53", Results: map[string]int64{"ok": 3, "timeout": 1},
			DurSum: 0.03, DurCount: 3, Buckets: []int64{0, 1, 3, 3, 3, 3, 3, 3, 3, 3}}}}}
	reg := prometheus.NewRegistry()
	reg.MustRegister(NewDNSCollector(src))
	rec := New("1")
	rec.AddSegment("dns", reg)
	rec.SetDNSFirewallOK(true)
	_, out := scrapeSeg(t, rec, "?segments=dns,core")
	for _, want := range []string{
		`runbox_dns_up 1`,
		`runbox_dns_firewall_ok 1`,
		`runbox_dns_cache_entries 12`,
		`runbox_dns_clients 3`,
		`runbox_dns_silent_clients 1`,
		`runbox_dns_unknown_clients_total 2`,
		`runbox_dns_refused_sources_total 4`,
		`runbox_dns_coalesced_total 5`,
		`runbox_dns_queries_total{driver="github",profile="root",qtype="A",rcode="NOERROR",scale_set="bbb-ci"} 9`,
		`runbox_dns_cache_hits_total{driver="github",profile="root",scale_set="bbb-ci"} 7`,
		`runbox_dns_cache_misses_total{driver="github",profile="root",scale_set="bbb-ci"} 3`,
		`runbox_dns_stale_served_total{driver="github",profile="root",scale_set="bbb-ci"} 1`,
		`runbox_dns_aaaa_filtered_total{driver="github",profile="root",scale_set="bbb-ci"} 2`,
		`runbox_dns_upstream_queries_total{result="timeout",upstream="192.0.2.10:53"} 1`,
		`runbox_dns_upstream_duration_seconds_bucket{upstream="192.0.2.10:53",le="0.025"} 3`,
		`runbox_dns_upstream_duration_seconds_count{upstream="192.0.2.10:53"} 3`,
		`runbox_dns_query_duration_seconds_bucket{driver="github",profile="root",scale_set="bbb-ci",source="cache",le="0.0005"} 3`,
		`runbox_dns_query_duration_seconds_count{driver="github",profile="root",scale_set="bbb-ci",source="cache"} 7`,
		`runbox_dns_listening{addr="10.213.0.1:53"} 1`,
		`runbox_dns_start_time_seconds 1.76286e+09`,
		`runbox_dns_upstream_info{upstream="192.0.2.11:53"} 1`,
		`runbox_dns_upstream_changes_total 1`,
		`runbox_dns_upstream_inflight 2`,
		`runbox_dns_tcp_queries_total 6`,
		`runbox_dns_truncated_total 1`,
		`runbox_dns_cache_evictions_total 8`,
		`runbox_dns_cache_capacity 50000`,
		`runbox_dns_dropped_total{reason="overload"} 3`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s", want)
		}
	}
	src.err = errors.New("down")
	_, out = scrapeSeg(t, rec, "?segments=dns")
	if !strings.Contains(out, "runbox_dns_up 0") || strings.Contains(out, "dns_queries_total") {
		t.Errorf("forwarder down: only up 0\n%s", out)
	}
	var nilRec *Recorder
	nilRec.SetDNSFirewallOK(false) // nil-safe
}

// Not listening yet (auto, waiting for the daemon): listening 0, addr "".
func TestDNSCollectorNotListening(t *testing.T) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(NewDNSCollector(&fakeDNSStats{s: dnsfwd.Snapshot{Up: true}}))
	rec := New("1")
	rec.AddSegment("dns", reg)
	if _, out := scrapeSeg(t, rec, "?segments=dns"); !strings.Contains(out, `runbox_dns_listening{addr=""} 0`) {
		t.Fatalf("not listening:\n%s", out)
	}
}
