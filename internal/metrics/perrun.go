package metrics

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// PerRun keeps per-workflow-run job histograms (rfc GHA-013):
// runbox_run_job_* and runbox_run_job_container_*, the labels of
// the matching runbox_job_* family plus workflow_run_id and event.
//
// It stores observations, not buckets: each job adds one value per family
// and label set, kept ttl after the job ended, persisted to a file so a
// restart doesn't drop runs inside their ttl. Histograms are built from the
// observations on every scrape.
type PerRun struct {
	ttl     time.Duration
	maxRuns int
	path    string // "" = not persisted
	log     func(msg string, args ...any)
	now     func() time.Time

	mu   sync.Mutex
	obs  []PerRunObs
	fams map[string]perRunFamily
	opts Options // NativeHistograms (set by EnablePerRun)
}

// PerRunObs is one observation of one job.
type PerRunObs struct {
	Family string    `json:"f"` // e.g. job_cpu_seconds
	Labels []string  `json:"l"` // values in the family's label order (incl. workflow_run_id, event)
	Value  float64   `json:"v"`
	Run    string    `json:"r"` // workflow_run_id (cap accounting)
	At     time.Time `json:"t"` // job end
}

type perRunFamily struct {
	desc    *prometheus.Desc
	buckets []float64
	labels  int // label count (incl. perRunLabels): stored observations must match
}

// perRunLabels are appended to the source family's labels.
var perRunLabels = []string{"workflow_run_id", "event"}

// NewPerRun creates the store and loads path (if it exists), dropping what
// expired while the daemon was down. log may be nil.
func NewPerRun(ttl time.Duration, maxRuns int, path string, log func(string, ...any)) *PerRun {
	if log == nil {
		log = func(string, ...any) {}
	}
	p := &PerRun{ttl: ttl, maxRuns: maxRuns, path: path, log: log, now: time.Now, fams: map[string]perRunFamily{}}
	p.load()
	return p
}

// family registers a histogram family: name is the part after
// runbox_run_ (e.g. job_cpu_seconds), labels those of the source family.
func (p *PerRun) family(name, help string, labels []string, buckets []float64) {
	if p == nil {
		return
	}
	l := append(append([]string{}, labels...), perRunLabels...)
	p.fams[name] = perRunFamily{
		desc:    prometheus.NewDesc(ns+"_run_"+name, help+" Per workflow run (metrics.perRun; series expire metrics.perRun.ttl after the job ended).", l, nil),
		buckets: buckets,
		labels:  len(l),
	}
}

// dropStaleLocked drops loaded observations whose label count doesn't match
// their family: state written by a version with another label set (e.g.
// before the driver label, rfc GHA-017) would otherwise be exported with
// shifted labels. Call after the families are registered.
func (p *PerRun) dropStaleLocked() {
	kept := p.obs[:0]
	for _, o := range p.obs {
		if f, ok := p.fams[o.Family]; !ok || len(o.Labels) == f.labels {
			kept = append(kept, o) // unknown families are skipped at scrape time
		}
	}
	if n := len(p.obs) - len(kept); n > 0 {
		p.log("per-run metrics: dropped observations stored with an older label set", "dropped", n)
	}
	p.obs = kept
}

// add records one job's observations (labels without workflow_run_id/event)
// and persists. Jobs without a run id are skipped.
func (p *PerRun) add(run, event string, obs []PerRunObs) {
	if p == nil || run == "" || len(obs) == 0 {
		return
	}
	at := p.now()
	p.mu.Lock()
	for _, o := range obs {
		if _, ok := p.fams[o.Family]; !ok {
			continue
		}
		o.Labels = append(append([]string{}, o.Labels...), run, event)
		o.Run, o.At = run, at
		p.obs = append(p.obs, o)
	}
	p.pruneLocked()
	data := p.encodeLocked()
	p.mu.Unlock()
	p.save(data)
}

// pruneLocked drops expired observations, then whole runs beyond maxRuns
// (least recently finished first). Reports whether anything was dropped.
func (p *PerRun) pruneLocked() bool {
	cut := p.now().Add(-p.ttl)
	kept := p.obs[:0]
	for _, o := range p.obs {
		if o.At.After(cut) {
			kept = append(kept, o)
		}
	}
	changed := len(kept) != len(p.obs)
	p.obs = kept
	if p.maxRuns <= 0 {
		return changed
	}
	last := map[string]time.Time{}
	for _, o := range p.obs {
		if o.At.After(last[o.Run]) {
			last[o.Run] = o.At
		}
	}
	if len(last) <= p.maxRuns {
		return changed
	}
	runs := make([]string, 0, len(last))
	for r := range last {
		runs = append(runs, r)
	}
	sort.Slice(runs, func(i, j int) bool { return last[runs[i]].Before(last[runs[j]]) })
	drop := map[string]bool{}
	for _, r := range runs[:len(runs)-p.maxRuns] {
		drop[r] = true
	}
	kept = p.obs[:0]
	for _, o := range p.obs {
		if !drop[o.Run] {
			kept = append(kept, o)
		}
	}
	p.obs = kept
	p.log("per-run metrics: metrics.perRun.maxRuns reached, dropped the oldest runs", "dropped", len(drop), "maxRuns", p.maxRuns)
	return true
}

// Describe implements prometheus.Collector.
func (p *PerRun) Describe(ch chan<- *prometheus.Desc) {
	if p == nil {
		return
	}
	for _, f := range p.fams {
		ch <- f.desc
	}
}

// Collect builds one histogram per family and label set.
func (p *PerRun) Collect(ch chan<- prometheus.Metric) {
	if p == nil {
		return
	}
	type agg struct {
		fam    perRunFamily
		labels []string
		values []float64
	}
	p.mu.Lock()
	var data []byte
	if p.pruneLocked() {
		data = p.encodeLocked()
	}
	groups := map[string]*agg{}
	var order []string
	for _, o := range p.obs {
		f, ok := p.fams[o.Family]
		if !ok {
			continue // family from another version (state file)
		}
		k := o.Family + "\xff" + strings.Join(o.Labels, "\xff")
		a := groups[k]
		if a == nil {
			a = &agg{fam: f, labels: o.Labels}
			groups[k] = a
			order = append(order, k)
		}
		a.values = append(a.values, o.Value)
	}
	opts := p.opts
	p.mu.Unlock()
	if data != nil {
		p.save(data)
	}
	for _, k := range order {
		a := groups[k]
		ho := opts.histOpts(prometheus.HistogramOpts{Buckets: a.fam.buckets})
		if m, err := buildHistogram(a.fam.desc, ho, a.values, a.labels); err == nil {
			ch <- m
		}
	}
}

// Len is the number of stored observations (tests, sizing).
func (p *PerRun) Len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.obs)
}

func (p *PerRun) encodeLocked() []byte {
	if p.path == "" {
		return nil
	}
	b, _ := json.Marshal(p.obs)
	return b
}

// save writes atomically; errors are logged, the in-memory state stays.
func (p *PerRun) save(data []byte) {
	if p.path == "" || data == nil {
		return
	}
	tmp := p.path + ".tmp"
	err := os.MkdirAll(filepath.Dir(p.path), 0o700)
	if err == nil {
		err = os.WriteFile(tmp, data, 0o600)
	}
	if err == nil {
		err = os.Rename(tmp, p.path)
	}
	if err != nil {
		p.log("per-run metrics: saving state failed", "path", p.path, "err", err)
	}
}

func (p *PerRun) load() {
	if p.path == "" {
		return
	}
	b, err := os.ReadFile(p.path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			p.log("per-run metrics: reading state failed", "path", p.path, "err", err)
		}
		return
	}
	var obs []PerRunObs
	if err := json.Unmarshal(b, &obs); err != nil {
		p.log("per-run metrics: state unreadable, starting empty", "path", p.path, "err", err)
		return
	}
	p.obs = obs
	p.pruneLocked()
}
