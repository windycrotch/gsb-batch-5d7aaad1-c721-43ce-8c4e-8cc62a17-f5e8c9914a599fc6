// Cross-profile checks: root bounds, global keys, distinct scale sets.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/bigbadbyte/runbox/internal/netfw"
)

// validateGlobal checks the root-only settings.
func validateGlobal(c *Config) error {
	var errs []error
	if !oneOf(c.LogLevel, "debug", "info", "warn", "error") {
		errs = append(errs, fmt.Errorf("logLevel: %q not one of debug|info|warn|error", c.LogLevel))
	}
	if !oneOf(c.LogFormat, "text", "json") {
		errs = append(errs, fmt.Errorf("logFormat: %q not one of text|json", c.LogFormat))
	}
	if c.MinRunners < 0 || c.MinRunners > c.MaxRunners || c.MaxRunners < 1 {
		errs = append(errs, errors.New("minRunners/maxRunners (root, absolute bounds): need 0 <= min <= max, max >= 1"))
	}
	errs = append(errs, c.Metrics.validate()...)
	errs = append(errs, c.RegistryCache.validate()...)
	errs = append(errs, c.DNS.validate()...)
	if err := checkRuntimeName(c.Run.Runtime); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, checkAllowedRuntimes(c.Run.AllowedRuntimes)...)
	if u := c.User; u == "root" || u == "0" {
		errs = append(errs, errors.New("user: root is the default; leave it empty to stay root"))
	}
	if _, err := netfw.ParseAllowList(c.Network.Allow, netip.Prefix{}); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (m MetricsConfig) validate() []error {
	var errs []error
	if l := m.Listen; l != "" {
		if _, port, err := net.SplitHostPort(l); err != nil || port == "" {
			errs = append(errs, fmt.Errorf("metrics.listen: %q is not host:port (e.g. 127.0.0.1:9464)", l))
		}
	}
	if pr := m.PerRun; pr.Enabled && pr.TTL.Duration <= 0 {
		errs = append(errs, errors.New("metrics.perRun.ttl: must be > 0 when metrics.perRun.enabled"))
	}
	return errs
}

func oneOf(v string, allowed ...string) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	return false
}

// checkBounds enforces root values of bounded options as absolute limits, and
// that all profiles' warm runners fit within the root maxRunners.
func checkBounds(root *Config, r *Resolved) error {
	var errs []error
	for _, p := range r.Profiles {
		if p.ID == DefaultProfile {
			continue
		}
		for _, o := range options {
			if err := o.checkBound(p.ID, root, p.Config); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(append(errs, checkWarmRunners(r)...)...)
}

// checkBound: profile value pc against the root value of a bounded option.
func (o option) checkBound(profile string, root, pc *Config) error {
	rv, pv, ok := o.boundValues(root, pc)
	if !ok {
		return nil
	}
	exceeds := o.bound == boundCeiling && (pv > rv || (o.zeroUnlimited && pv == 0))
	switch {
	case exceeds && pv == 0:
		return fmt.Errorf("aux.%s.%s=0 (unlimited) exceeds the root %s=%s (a profile may only lower it)", profile, o.key, o.key, o.get(root))
	case exceeds:
		return fmt.Errorf("aux.%s.%s=%s exceeds the root %s=%s (a profile may only lower it)", profile, o.key, o.get(pc), o.key, o.get(root))
	case o.bound == boundFloor && pv < rv:
		return fmt.Errorf("aux.%s.%s=%s is below the root %s=%s (a profile may only raise it)", profile, o.key, o.get(pc), o.key, o.get(root))
	}
	return nil
}

// boundValues: root and profile values of a bounded option; false when
// there's nothing to compare (unbounded, not numeric, or an unlimited root).
func (o option) boundValues(root, pc *Config) (rv, pv float64, ok bool) {
	if o.bound == boundNone {
		return 0, 0, false
	}
	rv, ok1 := o.numeric(root)
	pv, ok2 := o.numeric(pc)
	return rv, pv, ok1 && ok2 && !(o.zeroUnlimited && rv == 0) // root 0 = unlimited caps nothing
}

// checkWarmRunners: all profiles' minRunners fit within the root maxRunners.
func checkWarmRunners(r *Resolved) []error {
	sum := 0
	var parts []string
	for _, p := range r.Profiles {
		sum += p.MinRunners
		parts = append(parts, fmt.Sprintf("%s=%d", p.ID, p.MinRunners))
	}
	if sum <= r.GlobalMax {
		return nil
	}
	return []error{fmt.Errorf("warm runners of all profiles (%s, total %d) exceed the root maxRunners=%d",
		strings.Join(parts, " "), sum, r.GlobalMax)}
}

// tenant identifies the GitHub owner a URL belongs to (host/org).
func tenant(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return strings.ToLower(raw)
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	t := strings.ToLower(u.Host) + "/" + strings.ToLower(segs[0])
	if segs[0] == "enterprises" && len(segs) > 1 {
		t += "/" + strings.ToLower(segs[1])
	}
	return t
}

// crossCheck enforces invariants between profiles.
func crossCheck(ps []Profile) error {
	var errs []error
	type setKey struct{ url, group, name string }
	sets := map[setKey]string{}
	caches := map[string]Profile{}
	prefixes := map[string]string{}
	for _, p := range ps {
		// Prefixes identify runners and their repo-volume slots; one must never be
		// a prefix of another or cleanup could match the other profile's runners.
		for pre, other := range prefixes {
			if strings.HasPrefix(pre, p.Run.NamePrefix) || strings.HasPrefix(p.Run.NamePrefix, pre) {
				errs = append(errs, fmt.Errorf("profiles %q and %q have overlapping runner.namePrefix %q / %q", other, p.ID, pre, p.Run.NamePrefix))
			}
		}
		prefixes[p.Run.NamePrefix] = p.ID
		k := setKey{strings.ToLower(strings.TrimRight(p.URL, "/")), strings.ToLower(p.RunnerGroup), strings.ToLower(p.Config.Name)}
		if other, ok := sets[k]; ok {
			errs = append(errs, fmt.Errorf("profiles %q and %q register the same scale set %q in %s (runner group %q); give one a different name, url or runnerGroup",
				other, p.ID, p.Config.Name, p.URL, p.RunnerGroup))
		}
		sets[k] = p.ID
		// The shared volume must never span GitHub owners. The repo volume is
		// keyed by <owner>/<repo>, so different owners never meet in it.
		if h := p.Volumes.Shared().HostPath; h != "" {
			path := filepath.Clean(h)
			if other, ok := caches[path]; ok && tenant(other.URL) != tenant(p.URL) {
				errs = append(errs, fmt.Errorf("profiles %q (%s) and %q (%s) share volumes.shared.hostPath %s; a shared volume must never span GitHub owners. "+
					"Set aux.%s.volumes.shared.hostPath to its own directory, or \"\" to disable",
					other.ID, tenant(other.URL), p.ID, tenant(p.URL), path, p.ID))
			}
			caches[path] = p
		}
	}
	return errors.Join(errs...)
}
