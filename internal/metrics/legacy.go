package metrics

import (
	"strings"

	"github.com/bigbadbyte/runbox/internal/brand"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/proto"
)

// ns prefixes every metric family (runbox_...). Until 0.23.0 it was
// gha_scaleset; with Options.LegacyNames every family is served under both
// names so dashboards and alerts keep working across the upgrade (rfc
// RBX-001).
const ns = brand.MetricsNamespace

// legacyGatherer serves every runbox_* family of g a second time as
// gha_scaleset_*. Families with other names pass through once.
type legacyGatherer struct{ g prometheus.Gatherer }

func (l legacyGatherer) Gather() ([]*dto.MetricFamily, error) {
	fams, err := l.g.Gather()
	out := make([]*dto.MetricFamily, 0, 2*len(fams))
	for _, f := range fams {
		out = append(out, f)
		rest, ok := strings.CutPrefix(f.GetName(), brand.MetricsNamespace+"_")
		if !ok {
			continue
		}
		c := proto.Clone(f).(*dto.MetricFamily)
		c.Name = proto.String(brand.LegacyMetricsNamespace + "_" + rest)
		out = append(out, c)
	}
	return out, err
}

// withLegacy wraps gs when legacy names are on.
func (o Options) withLegacy(gs prometheus.Gatherers) prometheus.Gatherer {
	if !o.LegacyNames {
		return gs
	}
	return legacyGatherer{gs}
}
