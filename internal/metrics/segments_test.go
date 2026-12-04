package metrics

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

type fakeStats struct {
	m   map[string]int64
	err error
}

func (f fakeStats) Stats(context.Context) (map[string]int64, error) { return f.m, f.err }

func scrapeSeg(t *testing.T, r *Recorder, q string) (int, string) {
	t.Helper()
	srv := httptest.NewServer(r.Handler())
	defer srv.Close()
	resp, err := srv.Client().Get(srv.URL + "/metrics" + q)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestSegments(t *testing.T) {
	r := New("1.2.3")
	gw := prometheus.NewRegistry()
	gw.MustRegister(NewRegistryCacheCollector(fakeStats{m: map[string]int64{"blobHits": 7, "usedBytes": 1024, "staleServed": 2}}))
	r.AddSegment("registry_cache", gw)

	_, all := scrapeSeg(t, r, "")
	for _, want := range []string{"runbox_build_info", "go_goroutines", "runbox_registry_cache_up 1", "runbox_registry_cache_blob_hits_total 7", "runbox_registry_cache_stale_served_total 2"} {
		if !strings.Contains(all, want) {
			t.Errorf("default scrape lacks %q", want)
		}
	}
	_, onlyGW := scrapeSeg(t, r, "?segments=registry_cache")
	if strings.Contains(onlyGW, "go_goroutines") || strings.Contains(onlyGW, "runbox_build_info") || !strings.Contains(onlyGW, "registry_cache_used_bytes 1024") {
		t.Errorf("segments=registry_cache leaked other segments or lacks it:\n%s", onlyGW)
	}
	_, coreGo := scrapeSeg(t, r, "?segments=core,go")
	if strings.Contains(coreGo, "registry_cache_") || !strings.Contains(coreGo, "go_goroutines") {
		t.Error("segments=core,go wrong")
	}
	if code, _ := scrapeSeg(t, r, "?segments=nope"); code != 400 {
		t.Errorf("unknown segment: %d", code)
	}
	if got := strings.Join(r.Segments(), ","); got != "core,go,registry_cache" {
		t.Errorf("segments: %s", got)
	}
}

func TestRegistryCacheDown(t *testing.T) {
	r := New("1")
	gw := prometheus.NewRegistry()
	gw.MustRegister(NewRegistryCacheCollector(fakeStats{err: errors.New("no socket")}))
	r.AddSegment("registry_cache", gw)
	_, out := scrapeSeg(t, r, "?segments=registry_cache")
	if !strings.Contains(out, "runbox_registry_cache_up 0") || strings.Contains(out, "blob_hits") {
		t.Errorf("registry cache down: %s", out)
	}
}
