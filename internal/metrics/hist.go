package metrics

import (
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// Options are the global metrics switches (rfc GHA-013).
type Options struct {
	// Exemplars: attach {workflow_run_id, runner, event} to histogram
	// observations and serve OpenMetrics when the scraper asks for it.
	Exemplars bool
	// NativeHistograms: every histogram also carries a native (sparse)
	// form. Only visible in the protobuf exposition; the classic _bucket
	// series are always there.
	NativeHistograms bool
	// RunLabels: workflow_run_id, job_id, event on every runner series.
	RunLabels bool
	// LegacyNames: also serve every family under its 0.2x name
	// (gha_scaleset_*; rfc RBX-001).
	LegacyNames bool
}

// DefaultOptions: exemplars and legacy names on, the rest off (config
// defaults).
var DefaultOptions = Options{Exemplars: true, LegacyNames: true}

// Native histogram shape: factor 1.1 = schema 3 (buckets ~9% wide), at most
// 160 buckets per histogram (resolution is lowered beyond that, never reset).
const (
	nativeFactor     = 1.1
	nativeMaxBuckets = 160
)

// histOpts adds the native form to o if enabled.
func (o Options) histOpts(h prometheus.HistogramOpts) prometheus.HistogramOpts {
	if o.NativeHistograms {
		h.NativeHistogramBucketFactor = nativeFactor
		h.NativeHistogramMaxBucketNumber = nativeMaxBuckets
		h.NativeHistogramZeroThreshold = prometheus.DefNativeHistogramZeroThreshold
	}
	return h
}

// Run identifies the job behind an observation (exemplar labels).
type Run struct {
	WorkflowRunID, Runner, Event string
}

// exemplar returns the exemplar labels for r, nil if there is no run id or
// exemplars are off. Labels are dropped from the end (event, then runner)
// until they fit the OpenMetrics limit of 128 runes.
func (o Options) exemplar(r Run) prometheus.Labels {
	if !o.Exemplars || r.WorkflowRunID == "" {
		return nil
	}
	kv := [][2]string{{"workflow_run_id", r.WorkflowRunID}, {"runner", r.Runner}, {"event", r.Event}}
	for n := len(kv); n > 0; n-- {
		l, runes := prometheus.Labels{}, 0
		for _, p := range kv[:n] {
			if p[1] == "" {
				continue
			}
			l[p[0]] = p[1]
			runes += utf8.RuneCountInString(p[0]) + utf8.RuneCountInString(p[1])
		}
		if runes <= prometheus.ExemplarMaxRunes {
			return l
		}
	}
	return nil
}

// observe records v, with an exemplar for r when enabled.
func (o Options) observe(h prometheus.Observer, v float64, r Run) {
	if ex := o.exemplar(r); ex != nil {
		if eo, ok := h.(prometheus.ExemplarObserver); ok {
			eo.ObserveWithExemplar(v, ex)
			return
		}
	}
	h.Observe(v)
}

// builtHistogram is a histogram assembled at scrape time (per-run families):
// a regular prometheus.Histogram fed with the stored observations, exported
// under desc with the given label values. Works for classic and native.
type builtHistogram struct {
	desc   *prometheus.Desc
	labels []*dto.LabelPair
	h      *dto.Histogram
}

func (b builtHistogram) Desc() *prometheus.Desc { return b.desc }
func (b builtHistogram) Write(m *dto.Metric) error {
	m.Label = b.labels
	m.Histogram = b.h
	return nil
}

func buildHistogram(desc *prometheus.Desc, opts prometheus.HistogramOpts, values []float64, labelValues []string) (prometheus.Metric, error) {
	opts.Name = "built" // the histogram is only a calculator; desc names the series
	h := prometheus.NewHistogram(opts)
	for _, v := range values {
		h.Observe(v)
	}
	var m dto.Metric
	if err := h.Write(&m); err != nil {
		return nil, err
	}
	m.Histogram.CreatedTimestamp = nil
	return builtHistogram{desc: desc, labels: prometheus.MakeLabelPairs(desc, labelValues), h: m.Histogram}, nil
}
