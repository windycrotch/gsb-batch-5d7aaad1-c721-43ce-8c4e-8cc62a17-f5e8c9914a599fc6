package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Registry names usable in runner.registries: a host
// (optionally host:port), as written in image references. "docker.io" is the
// Docker Hub name for unqualified images like "busybox".
var reRegistry = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*(:[0-9]{1,5})?$`)

// validate checks the global registryCache section.
func (g RegistryCacheConfig) validate() []error {
	if !g.Enabled {
		return nil
	}
	var errs []error
	for _, check := range []func() []error{g.validateListen, g.validatePaths, g.Storage.validate(g.Dir), g.Eviction.validate} {
		errs = append(errs, check()...)
	}
	for i, r := range g.Rules {
		errs = append(errs, r.validate(fmt.Sprintf("registryCache.rules[%d]", i))...)
	}
	return errs
}

func (g RegistryCacheConfig) validateListen() []error {
	if _, err := ParseListen("registryCache.listen", g.Listen, RegistryCachePort); err != nil {
		return []error{err}
	}
	return nil
}

func (g RegistryCacheConfig) validatePaths() []error {
	var errs []error
	for k, p := range map[string]string{"registryCache.control": g.Control, "registryCache.dir": g.Dir} {
		if !filepath.IsAbs(p) {
			errs = append(errs, fmt.Errorf("%s: %q must be an absolute path", k, p))
		}
	}
	return errs
}

// validate returns the storage check (dir: the cache dir the image must not be in).
func (st CacheStorage) validate(dir string) func() []error {
	return func() []error {
		var errs []error
		if img := st.Image; img != "" && img != "none" {
			if !filepath.IsAbs(img) {
				errs = append(errs, fmt.Errorf("registryCache.storage.image: %q must be an absolute path (or \"none\")", img))
			}
			if st.Cap != "hard" {
				errs = append(errs, fmt.Errorf("registryCache.storage.image needs storage.cap: hard"))
			}
			if c, d := filepath.Clean(img), filepath.Clean(dir); c == d || strings.HasPrefix(c, d+"/") {
				errs = append(errs, fmt.Errorf("registryCache.storage.image %q must not be inside registryCache.dir", img))
			}
		}
		if _, err := ParseSize(st.Limit); err != nil {
			errs = append(errs, fmt.Errorf("registryCache.storage.limit: %w", err))
		}
		if st.Cap != "hard" && st.Cap != "soft" {
			errs = append(errs, fmt.Errorf("registryCache.storage.cap: %q not one of hard|soft", st.Cap))
		}
		return errs
	}
}

func (e CacheEviction) validate() []error {
	var errs []error
	switch e.Strategy {
	case "lru", "oldest", "ttl":
	default:
		errs = append(errs, fmt.Errorf("registryCache.eviction.strategy: %q not one of lru|oldest|ttl", e.Strategy))
	}
	if e.LowWater <= 0 || e.HighWater > 100 || e.LowWater >= e.HighWater {
		errs = append(errs, fmt.Errorf("registryCache.eviction: need 0 < lowWater (%d) < highWater (%d) <= 100", e.LowWater, e.HighWater))
	}
	if e.SweepInterval.Duration < 10e9 {
		errs = append(errs, fmt.Errorf("registryCache.eviction.sweepInterval: at least 10s"))
	}
	for _, x := range e.Exclude {
		if _, err := regexp.Compile(x); err != nil {
			errs = append(errs, fmt.Errorf("registryCache.eviction.exclude %q: %w", x, err))
		}
	}
	return errs
}

func (r CacheRule) validate(at string) []error {
	var errs []error
	if r.Match == "" {
		errs = append(errs, fmt.Errorf("%s.match: required (regexp on <registry>/<repo>, e.g. '^docker\\.io/library/')", at))
	} else if _, err := regexp.Compile(r.Match); err != nil {
		errs = append(errs, fmt.Errorf("%s.match %q: %w", at, r.Match, err))
	}
	errs = append(errs, r.validateEviction(at)...)
	if r.StaleMaxAge != nil && r.StaleMaxAge.Duration <= 0 {
		errs = append(errs, fmt.Errorf("%s.staleMaxAge: must be > 0", at))
	}
	if t := r.UpstreamTimeout; t != nil && (t.Duration < time.Second || t.Duration > 10*time.Minute) {
		errs = append(errs, fmt.Errorf("%s.upstreamTimeout: between 1s and 10m", at))
	}
	if r.empty() {
		errs = append(errs, fmt.Errorf("%s (match %q): sets nothing (eviction, staleOnError, staleMaxAge, upstreamTimeout or cache)", at, r.Match))
	}
	return errs
}

// empty: the rule matches but changes nothing.
func (r CacheRule) empty() bool {
	return r.Eviction == nil && r.StaleOnError == nil && r.StaleMaxAge == nil && r.UpstreamTimeout == nil && r.Cache == nil
}

func (r CacheRule) validateEviction(at string) []error {
	ev := r.Eviction
	if ev == nil {
		return nil
	}
	var errs []error
	if ev.Pin && ev.MaxAge != nil {
		errs = append(errs, fmt.Errorf("%s.eviction: pin and maxAge exclude each other (pinned images never expire)", at))
	}
	if ev.MaxAge != nil && ev.MaxAge.Duration <= 0 {
		errs = append(errs, fmt.Errorf("%s.eviction.maxAge: must be > 0 (use pin: true to never evict)", at))
	}
	if ev.Pin && r.Cache != nil && !*r.Cache {
		errs = append(errs, fmt.Errorf("%s: eviction.pin with cache: false makes no sense", at))
	}
	return errs
}

// ImagePath is the effective disk image of the cache ("" = plain directory):
// cap: hard defaults to <dir>.img, "none" opts out.
func (g RegistryCacheConfig) ImagePath() string {
	switch {
	case g.Storage.Cap != "hard" || g.Storage.Image == "none":
		return ""
	case g.Storage.Image != "":
		return g.Storage.Image
	}
	return filepath.Clean(g.Dir) + ".img"
}

// checkRegistries validates a profile's runner.registries against the registry cache.
func checkRegistries(c *Config, gw RegistryCacheConfig) []error {
	var errs []error
	if len(c.Run.Registries) == 0 {
		return nil
	}
	if !gw.Enabled {
		return []error{fmt.Errorf("runner.registries is set but registryCache.enabled is false")}
	}
	if c.Run.RegistryMirror != "" {
		errs = append(errs, fmt.Errorf("runner.registryMirror and runner.registries both set: with the registry cache, drop registryMirror"))
	}
	seen := map[string]bool{}
	for _, r := range c.Run.Registries {
		n := strings.ToLower(r)
		if !reRegistry.MatchString(n) {
			errs = append(errs, fmt.Errorf("runner.registries: %q is not a registry host (e.g. docker.io, ghcr.io, 123.dkr.ecr.eu-west-1.amazonaws.com)", r))
		}
		if seen[n] {
			errs = append(errs, fmt.Errorf("runner.registries: %q listed twice", r))
		}
		seen[n] = true
	}
	return errs
}

// ParseSize parses cache sizes ("50GiB", "512MiB", "10G", "1500"); "" = 0.
func ParseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" {
		return 0, nil
	}
	units := []struct {
		suf string
		mul float64
	}{
		{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10},
		{"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3},
		{"T", 1e12}, {"G", 1e9}, {"M", 1e6}, {"K", 1e3}, {"B", 1},
	}
	for _, u := range units {
		if strings.HasSuffix(s, u.suf) {
			n, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(s, u.suf)), 64)
			if err != nil || n < 0 {
				return 0, fmt.Errorf("bad size %q (use e.g. 50GiB, 512MiB)", s)
			}
			return int64(n * u.mul), nil
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("bad size %q (use e.g. 50GiB, 512MiB)", s)
	}
	return n, nil
}
