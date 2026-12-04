package metrics

import (
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// series renders gathered metrics as sorted "name{k=v,...} value" lines.
func series(t *testing.T, g prometheus.Gatherer) []string {
	t.Helper()
	mfs, err := g.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			var ls []string
			for _, l := range m.GetLabel() {
				ls = append(ls, l.GetName()+"="+l.GetValue())
			}
			v := m.GetGauge().GetValue() + m.GetCounter().GetValue() + float64(m.GetHistogram().GetSampleCount())
			out = append(out, mf.GetName()+"{"+strings.Join(ls, ",")+"} "+strconv.FormatFloat(v, 'f', -1, 64))
		}
	}
	sort.Strings(out)
	return out
}

func TestCloneCollector(t *testing.T) {
	c := NewCloneCollector()
	c.Add("/srv/d", func() CloneStats {
		return CloneStats{Volumes: []string{"dockerdata"}, URI: "/srv/d", Backend: "btrfs", ActiveBytes: 4096, LatestBytes: -1, ActiveAgeSeconds: 60,
			VolumeLimit: 8192, BaseLimit: 2048, Clones: map[string][2]int64{"r1": {16, 4112}},
			Layers: []LayerStats{{Layer: "pool", Size: 1000, Free: 100, Warn: 200, Reserve: 50, Slack: 10, BelowWarn: true},
				{Layer: "host", Size: -1, Free: -1}}}
	})
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	got := strings.Join(series(t, reg), "\n")
	want := strings.Join([]string{
		"runbox_volume_base_age_seconds{uri=/srv/d,volume=dockerdata} 60",
		"runbox_volume_base_bytes{backend=btrfs,slot=active,uri=/srv/d,volume=dockerdata} 4096",
		"runbox_volume_clone_bytes{kind=own,runner=r1,uri=/srv/d,volume=dockerdata} 16",
		"runbox_volume_clone_bytes{kind=total,runner=r1,uri=/srv/d,volume=dockerdata} 4112",
		"runbox_volume_clone_size_limit_bytes{uri=/srv/d,volume=dockerdata} 2048",
		"runbox_volume_fs_below{layer=pool,level=reserve,uri=/srv/d,volume=dockerdata} 0",
		"runbox_volume_fs_below{layer=pool,level=warn,uri=/srv/d,volume=dockerdata} 1",
		"runbox_volume_fs_free_bytes{layer=pool,uri=/srv/d,volume=dockerdata} 100",
		"runbox_volume_fs_level_bytes{layer=pool,level=reserve,uri=/srv/d,volume=dockerdata} 50",
		"runbox_volume_fs_level_bytes{layer=pool,level=slack,uri=/srv/d,volume=dockerdata} 10",
		"runbox_volume_fs_level_bytes{layer=pool,level=warn,uri=/srv/d,volume=dockerdata} 200",
		"runbox_volume_fs_used_bytes{layer=pool,uri=/srv/d,volume=dockerdata} 900",
		"runbox_volume_size_limit_bytes{uri=/srv/d,volume=dockerdata} 8192",
	}, "\n")
	if got != want { // latest and the host layer unknown: left out
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	c.Add("/srv/empty", func() CloneStats {
		return CloneStats{Volumes: []string{"x"}, URI: "/srv/empty", ActiveBytes: -1, LatestBytes: -1}
	})
	if n := len(series(t, reg)); n != 13 {
		t.Fatalf("an empty pool with unknown sizes adds no series: %d", n)
	}
	c.Add("/srv/shared", func() CloneStats {
		return CloneStats{Volumes: []string{"a", "b"}, URI: "/srv/shared", ActiveBytes: 1, LatestBytes: -1}
	})
	if n := len(series(t, reg)); n != 15 {
		t.Fatalf("a pool shared by two volumes reports each: %d", n)
	}
}

func TestCloneEvents(t *testing.T) {
	r := New("t")
	p := r.Profile(ProfileID{Profile: "root", ScaleSet: "ci", Driver: "github"})
	p.ClonePromotion("dockerdata", "promoted", "")
	p.ClonePromotion("dockerdata", "skipped", "too_large")
	p.CloneSetup("dockerdata", 0.002)
	var nilP *Profile
	nilP.ClonePromotion("v", "x", "y")
	nilP.CloneSetup("v", 1)
	var lines []string
	for _, l := range series(t, r.reg) {
		if strings.HasPrefix(l, "runbox_volume_") {
			lines = append(lines, l)
		}
	}
	got := strings.Join(lines, "\n")
	for _, w := range []string{
		"runbox_volume_refresh_total{driver=github,profile=root,reason=too_large,result=skipped,scale_set=ci,volume=dockerdata} 1",
		"runbox_volume_refresh_total{driver=github,profile=root,reason=,result=promoted,scale_set=ci,volume=dockerdata} 1",
		"runbox_volume_clone_seconds{driver=github,profile=root,scale_set=ci,volume=dockerdata} 1",
	} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %s in:\n%s", w, got)
		}
	}
}
