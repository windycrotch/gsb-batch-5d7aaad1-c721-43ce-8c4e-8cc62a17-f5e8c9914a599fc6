package metrics

// Runner image info (0.21.1): which runner image versions a profile's live
// runners run. Found needed when runners of two images (one with a broken
// job hook) ran side by side and no log or metric said which job ran which.

import (
	"sort"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
)

type runnerImages struct {
	imageInfo *prometheus.GaugeVec // profile labels + image, version
}

func newRunnerImages() runnerImages {
	return runnerImages{imageInfo: gaugeVec("runner_image_info",
		"Live runners per runner image (reference) and its version (the image's version label; empty for images built before 0.21.1).",
		pl("image", "version"))}
}

// RunnerImage is one runner's image for RunnerImages.
type RunnerImage struct{ Ref, Version string }

// RunnerImages sets the live-runner count per image and version; images
// that no longer run drop out (no stale series).
func (p *Profile) RunnerImages(rs []RunnerImage) {
	if p == nil {
		return
	}
	n := map[RunnerImage]int{}
	for _, r := range rs {
		n[r]++
	}
	keys := make([]RunnerImage, 0, len(n))
	for k := range n {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Ref+keys[i].Version < keys[j].Ref+keys[j].Version })
	p.r.runnerImages.imageInfo.DeletePartialMatch(p.l)
	for _, k := range keys {
		l := p.with("image", k.Ref)
		l["version"] = k.Version
		p.r.runnerImages.imageInfo.With(l).Set(float64(n[k]))
	}
}

// imageLabel trims a digest-pinned reference for logs ("" stays "").
func imageLabel(ref string) string {
	if i := strings.Index(ref, "@sha256:"); i > 0 {
		return ref[:i+len("@sha256:")+12]
	}
	return ref
}
