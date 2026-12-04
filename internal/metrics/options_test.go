package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// scrapeAs fetches /metrics with an Accept header.
func scrapeAs(t *testing.T, rec *Recorder, query, accept string) (string, string) {
	t.Helper()
	srv := httptest.NewServer(rec.Handler())
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/metrics"+query, nil)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.Header.Get("Content-Type"), string(b)
}

const acceptOM = "application/openmetrics-text;version=1.0.0,text/plain;version=0.0.4;q=0.5"

func collectorRec(t *testing.T, o Options) (*RunnerCollector, *fakeRunners, *Recorder) {
	t.Helper()
	c := NewRunnerCollector(cgFixture(t, "cid1"), nil, nil, o)
	src := &fakeRunners{}
	c.Add(src)
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	rec := New("1", o)
	rec.AddSegment("runners", reg)
	return c, src, rec
}

func TestRunLabels(t *testing.T) {
	for _, on := range []bool{false, true} {
		_, src, rec := collectorRec(t, Options{RunLabels: on})
		src.rs = []RunnerSnapshot{runSnap("1001")}
		_, out := scrapeSeg(t, rec, "?segments=runners")
		cpu := grepLines(out, "runbox_runner_cpu_seconds_total{")
		has := strings.Contains(cpu, `workflow_run_id="1001"`) && strings.Contains(cpu, `job_id="job-1001"`) && strings.Contains(cpu, `event="push"`)
		if has != on {
			t.Errorf("runLabels=%v: runner series %s", on, cpu)
		}
		// job_info has them either way, exactly once
		info := grepLines(out, "runbox_runner_job_info{")
		if strings.Count(info, "workflow_run_id=") != 1 || !strings.Contains(info, `workflow_run_id="1001"`) {
			t.Errorf("runLabels=%v: job_info %s", on, info)
		}
	}
}

func TestExemplars(t *testing.T) {
	c, _, rec := collectorRec(t, Options{Exemplars: true})
	c.Finish(testID, runSnap("1001"))
	rec.Profile(testID).JobCompleted("succeeded", 90*time.Second, Run{WorkflowRunID: "1001", Runner: "r-1001", Event: "push"})
	ct, out := scrapeAs(t, rec, "?segments=core,runners", acceptOM)
	if !strings.HasPrefix(ct, "application/openmetrics-text") {
		t.Fatalf("content type %q", ct)
	}
	// exemplar label order is not fixed (map): check each label
	for metric, val := range map[string]string{
		`runbox_job_cpu_seconds_bucket{`:      `} 5.0 `, // job cpu = 5 s
		`runbox_job_duration_seconds_bucket{`: `} 90.0 `,
	} {
		var hit string
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, metric) && strings.Contains(l, " # {") {
				hit = l
			}
		}
		ex := hit[strings.Index(hit, " # {")+1:]
		for _, want := range []string{`workflow_run_id="1001"`, `runner="r-1001"`, `event="push"`, val} {
			if !strings.Contains(ex, want) {
				t.Errorf("%s exemplar %q lacks %s", metric, ex, want)
			}
		}
	}
	// plain text scrapers: no exemplars, same sample names
	ct, txt := scrapeAs(t, rec, "?segments=core,runners", "")
	if !strings.HasPrefix(ct, "text/plain") || strings.Contains(txt, "# {") {
		t.Errorf("text format changed: %q", ct)
	}
	if !strings.Contains(txt, "runbox_jobs_completed_total{") || !strings.Contains(out, "runbox_jobs_completed_total{") {
		t.Error("counter names differ between formats")
	}
}

func TestExemplarsOff(t *testing.T) {
	c, _, rec := collectorRec(t, Options{})
	c.Finish(testID, runSnap("1001"))
	ct, out := scrapeAs(t, rec, "?segments=runners", acceptOM)
	if !strings.HasPrefix(ct, "text/plain") || strings.Contains(out, "# {") {
		t.Errorf("exemplars off must serve plain text without exemplars: %q", ct)
	}
}

func TestExemplarLabelLimit(t *testing.T) {
	o := Options{Exemplars: true}
	long := strings.Repeat("r", 90)
	l := o.exemplar(Run{WorkflowRunID: "21667643306", Runner: long, Event: "pull_request"})
	if l["workflow_run_id"] != "21667643306" || l["event"] != "" {
		t.Errorf("want event dropped first, got %v", l)
	}
	if o.exemplar(Run{Runner: "x"}) != nil {
		t.Error("exemplar without a run id")
	}
}

// native histograms: gathered with a native part when on, never in text.
func TestNativeHistograms(t *testing.T) {
	for _, on := range []bool{false, true} {
		c, _, rec := collectorRec(t, Options{NativeHistograms: on})
		p := NewPerRun(time.Hour, 10, "", nil)
		c.EnablePerRun(p)
		pr := prometheus.NewRegistry()
		pr.MustRegister(p)
		rec.AddSegment("per_run", pr)
		c.Finish(testID, runSnap("1001"))
		rec.Profile(testID).JobCompleted("succeeded", 90*time.Second, Run{})
		g, _ := rec.gatherer("")
		mfs, err := g.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"runbox_job_cpu_seconds", "runbox_run_job_cpu_seconds", "runbox_job_duration_seconds", "runbox_job_container_cpu_seconds"} {
			h := histOf(mfs, name)
			if h == nil {
				if name == "runbox_job_container_cpu_seconds" {
					continue // no nested containers in this fixture
				}
				t.Fatalf("native=%v: %s missing", on, name)
			}
			native := h.Schema != nil
			if native != on {
				t.Errorf("native=%v: %s schema=%v", on, name, h.Schema)
			}
			if len(h.Bucket) == 0 {
				t.Errorf("native=%v: %s lost its classic buckets", on, name)
			}
		}
		_, txt := scrapeAs(t, rec, "", "")
		if !strings.Contains(txt, `runbox_run_job_cpu_seconds_bucket{`) || !strings.Contains(txt, `runbox_job_cpu_seconds_bucket{`) {
			t.Errorf("native=%v: text exposition lost _bucket", on)
		}
	}
}

func histOf(mfs []*dto.MetricFamily, name string) *dto.Histogram {
	for _, mf := range mfs {
		if mf.GetName() == name && len(mf.Metric) > 0 {
			return mf.Metric[0].Histogram
		}
	}
	return nil
}

func TestJobSummaryLog(t *testing.T) {
	c, _, _ := collectorRec(t, Options{})
	var got []any
	c.SetLogger(func(msg string, args ...any) {
		if msg == "job summary" {
			got = args
		}
	})
	c.Finish(testID, runSnap("1001"))
	m := map[any]any{}
	for i := 0; i+1 < len(got); i += 2 {
		m[got[i]] = got[i+1]
	}
	if m["run"] != "1001" || m["event"] != "push" || m["cpu_s"] != 5.0 || m["mem_peak"] != int64(2097152) || m["io_write"] != int64(200) {
		t.Errorf("summary %v", m)
	}
}
