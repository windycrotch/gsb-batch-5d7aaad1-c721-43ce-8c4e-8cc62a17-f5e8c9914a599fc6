package config

import (
	"strings"

	"github.com/bigbadbyte/runbox/internal/brand"
)

// The env prefix was GHA_SCALESET_ until 0.23.0 and is RUNBOX_ from 1.0.0
// (rfc RBX-001). Through 1.x every variable is also read under the old
// prefix, with a deprecation warning; when both are set the new one wins and
// the old one is ignored (also with a warning, so a stale drop-in is seen).

// legacyEnvLookup: a lookup of RUNBOX_<X> that falls back to GHA_SCALESET_<X>.
func legacyEnvLookup(getenv func(string) (string, bool)) func(string) (string, bool) {
	return func(name string) (string, bool) {
		if v, ok := getenv(name); ok {
			return v, ok
		}
		rest, ok := strings.CutPrefix(name, brand.EnvPrefix)
		if !ok {
			return "", false
		}
		old := brand.LegacyEnvPrefix + rest
		if v, ok := getenv(old); ok {
			deprecated("env %s is deprecated, use %s (accepted until 2.0.0)", old, name)
			return v, ok
		}
		return "", false
	}
}

// legacyEnviron rewrites GHA_SCALESET_<X>=v entries to RUNBOX_<X>=v (for the
// parsers that scan the whole environment: aux profiles, volumes). An old
// entry whose new name is also set is dropped.
func legacyEnviron(environ []string) []string {
	set := map[string]bool{}
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		set[k] = true
	}
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		rest, ok := strings.CutPrefix(k, brand.LegacyEnvPrefix)
		if !ok {
			out = append(out, kv)
			continue
		}
		nk := brand.EnvPrefix + rest
		if set[nk] {
			deprecated("env %s ignored: %s is set too (old prefix, accepted until 2.0.0)", k, nk)
			continue
		}
		deprecated("env %s is deprecated, use %s (accepted until 2.0.0)", k, nk)
		out = append(out, nk+"="+v)
	}
	return out
}
