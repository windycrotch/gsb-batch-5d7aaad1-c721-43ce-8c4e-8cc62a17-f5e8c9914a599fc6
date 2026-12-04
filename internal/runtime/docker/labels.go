package docker

import (
	"strings"

	"github.com/bigbadbyte/runbox/internal/brand"
)

// Labels put on every runner container so leftovers can be found after a
// restart. 1.x writes each under its runbox name and its 0.2x name
// (io.bbb.gha-scaleset.*) and reads either, so runners started before an
// upgrade are adopted, and a rolled-back 0.2x daemon still adopts runners
// started by 1.x (rfc RBX-001).
var (
	LabelManaged  = brand.Label("managed")
	LabelScaleSet = brand.Label("scaleset")
	LabelRunner   = brand.Label("runner")
	// LabelOwner = "<profile>/<scale set name>": the unit of ownership. Each
	// profile's scaler only lists/removes containers carrying its own owner key.
	LabelOwner = brand.Label("owner")
	// LabelProfile is informational (docker ps --filter label=...profile=gloss).
	LabelProfile = brand.Label("profile")
	// LabelCacheToken carries the runner's registry cache token so a
	// restarted daemon can re-register its adopted runners (rfc GHA-006).
	// Visible to Docker API users only, who are root-equivalent anyway.
	LabelCacheToken = brand.Label("registry-cache-token")
	// labelCacheTokenOld: runners started by < 0.6.0 (read only, so a daemon
	// upgrade re-registers their tokens).
	labelCacheTokenOld = brand.LegacyLabel("gateway-token")

	// LabelContract is the image label declaring which CI driver contract the
	// image implements, e.g. "github/v1". Drivers refuse images with a
	// different one.
	LabelContract = brand.Label("contract")
	// LabelRuntime records the backend (runner.runtime) that started a runner,
	// so adoption after a runtime change knows the leftover's backend.
	LabelRuntime = brand.Label("runtime")
	// LabelRuntimes lists the runtimes a runner image supports
	// ("sysbox-runc,runc"); images without it support sysbox-runc only.
	LabelRuntimes = brand.Label("runtimes")
	// Runner image version labels (image/Dockerfile).
	LabelRunnerVersion  = brand.Label("runner-version")
	LabelRunnerRevision = brand.Label("runner-revision")
	// LabelSticky marks a sticky runner (its key); LabelStickyBase is the
	// image its kept state was committed from (rfc GHA-026).
	LabelSticky     = brand.Label("sticky")
	LabelStickyBase = brand.Label("sticky-base")
)

// legacyKey is k's 0.2x name (k itself for labels that aren't runbox's).
func legacyKey(k string) string {
	if rest, ok := strings.CutPrefix(k, brand.LabelPrefix); ok {
		return brand.LegacyLabel(rest)
	}
	return k
}

// label reads k from l: the runbox name, else the 0.2x name.
func label(l map[string]string, k string) string {
	if v := l[k]; v != "" {
		return v
	}
	return l[legacyKey(k)]
}

// setLabel writes k=v under both names.
func setLabel(l map[string]string, k, v string) {
	l[k] = v
	if o := legacyKey(k); o != k {
		l[o] = v
	}
}
