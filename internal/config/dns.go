package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/bigbadbyte/runbox/internal/dnsfwd"
)

// validate checks the global dns section (rfc GHA-018).
func (d DNSConfig) validate() []error {
	var errs []error
	if len(d.Upstreams) == 0 {
		errs = append(errs, errors.New("dns.upstreams: empty (default [host]: what the host uses)"))
	}
	for _, u := range d.Upstreams {
		if _, err := dnsfwd.ParseUpstream(u); err != nil {
			errs = append(errs, err)
		}
	}
	if d.Timeout.Duration < 100*time.Millisecond || d.Timeout.Duration > 10*time.Second {
		errs = append(errs, errors.New("dns.timeout: between 100ms and 10s"))
	}
	if d.Attempts < 1 || d.Attempts > 10 {
		errs = append(errs, errors.New("dns.attempts: between 1 and 10"))
	}
	if d.CheckInterval.Duration < 10*time.Second {
		errs = append(errs, errors.New("dns.checkInterval: at least 10s"))
	}
	errs = append(errs, d.Cache.validate()...)
	if !d.Enabled {
		return errs
	}
	return append(errs, d.validateEndpoints()...)
}

func (d DNSConfig) validateEndpoints() []error {
	var errs []error
	if _, err := ParseListen("dns.listen", d.Listen, DNSPort); err != nil {
		errs = append(errs, err)
	}
	if !filepath.IsAbs(d.Control) {
		errs = append(errs, fmt.Errorf("dns.control: %q must be an absolute path", d.Control))
	}
	return errs
}

func (c DNSCacheConfig) validate() []error {
	var errs []error
	if c.MaxEntries < 100 {
		errs = append(errs, errors.New("dns.cache.maxEntries: at least 100"))
	}
	if c.MinTTL.Duration < 0 || c.NegativeTTL.Duration < 0 || c.ServeStale.Duration < 0 {
		errs = append(errs, errors.New("dns.cache: minTTL, negativeTTL, serveStale >= 0"))
	}
	if c.MaxTTL.Duration <= 0 || c.MaxTTL.Duration < c.MinTTL.Duration {
		errs = append(errs, errors.New("dns.cache: need 0 < maxTTL and minTTL <= maxTTL"))
	}
	return errs
}

// checkRunnerDNS resolves runner.dns.use "auto" (forwarder where enabled
// and supported, else host) and validates a runner config's runner.dns
// against the forwarder and the platform.
func checkRunnerDNS(caps Capabilities, c *Config, d DNSConfig) []error {
	var errs []error
	if dnsfwd.Policy(c.Run.DNS.AAAA) == nil {
		errs = append(errs, fmt.Errorf("runner.dns.aaaa: %q not one of onlyIfNoA|strip|pass", c.Run.DNS.AAAA))
	}
	if c.Run.DNS.Use == "auto" {
		c.Run.DNS.Use = "host"
		if caps.DNSForwarder && d.Enabled {
			c.Run.DNS.Use = "forwarder"
		}
	}
	switch c.Run.DNS.Use {
	case "host":
		return errs
	case "forwarder":
	default:
		return append(errs, fmt.Errorf("runner.dns.use: %q not one of forwarder|host", c.Run.DNS.Use))
	}
	if !caps.DNSForwarder {
		errs = append(errs, fmt.Errorf("runner.dns.use: forwarder is not supported on %s (the forwarder must run on the host of the runner bridge); set runner.dns.use: host and dns.enabled: false", caps.OS))
	} else if !d.Enabled {
		errs = append(errs, errors.New("runner.dns.use: forwarder needs dns.enabled: true (or set runner.dns.use: host)"))
	}
	return errs
}
