package metrics

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func scrapeAll(t *testing.T, r *Recorder) string {
	t.Helper()
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	b, _ := io.ReadAll(rec.Body)
	return string(b)
}

func TestMetricsUseRunboxNamespace(t *testing.T) {
	r := New("1.0.0", Options{})
	r.SetGlobalMax(3)
	out := scrapeAll(t, r)
	if !strings.Contains(out, "runbox_global_max_runners 3") {
		t.Fatalf("no runbox_global_max_runners:\n%s", out)
	}
	if strings.Contains(out, "gha_scaleset_") {
		t.Fatal("legacy names served without LegacyNames")
	}
}

func TestLegacyNamesServeEveryFamilyTwice(t *testing.T) {
	r := New("1.0.0", Options{LegacyNames: true})
	r.SetGlobalMax(3)
	extra := prometheus.NewRegistry()
	extra.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{Name: "runbox_dns_listening", Help: "x"}))
	extra.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{Name: "unrelated_total", Help: "x"}))
	r.AddSegment("dns", extra)
	out := scrapeAll(t, r)
	for _, want := range []string{"runbox_global_max_runners 3", "gha_scaleset_global_max_runners 3",
		"runbox_dns_listening 0", "gha_scaleset_dns_listening 0", "# HELP gha_scaleset_build_info"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Count(out, "unrelated_total 0") != 1 {
		t.Error("only runbox_* families get a legacy copy")
	}
}

func TestLegacyNamesWithSegmentsQuery(t *testing.T) {
	r := New("1.0.0", Options{LegacyNames: true})
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics?segments=core", nil))
	if !strings.Contains(rec.Body.String(), "gha_scaleset_build_info") {
		t.Fatal("legacy copy missing with ?segments=")
	}
}
