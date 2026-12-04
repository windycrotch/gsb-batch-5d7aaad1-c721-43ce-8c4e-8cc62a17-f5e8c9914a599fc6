package config

// dnsOptions: the runner DNS forwarder (rfc GHA-018). dns.* is host-wide
// (one forwarder; upstreams and cache identical for every runner config),
// runner.dns.* per runner config.
func dnsOptions() []option {
	return concat(dnsServiceOptions(), dnsCacheOptions(), runnerDNSOptions())
}

func dnsServiceOptions() []option {
	return []option{
		mk("dns.enabled", kBool, "true", "Run the runner DNS forwarder (runbox dns, own service runbox-dns): caching, retrying, IPv6-aware resolver on the runner bridge (rfc GHA-018). Runners use it by default (runner.dns.use).",
			func() (func(*Config, string) error, func(*Config) string) {
				return boolean(func(c *Config) *bool { return &c.DNS.Enabled })
			}).root(),
		mk("dns.listen", kString, "auto", "Address the forwarder listens on (UDP+TCP) and runners use. auto (default; auto:<port> for another port than 53): the runner network's gateway IP, detected by the daemon and announced to the forwarder (rfc GHA-020). An explicit ip:port must be that IP (checked at start). Opened in the runner firewall.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.DNS.Listen })
			}).root(),
		mk("dns.control", kString, "/run/runbox-dns/control.sock", "Unix socket between daemon and forwarder (runner registration, stats). Never exposed to runners.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.DNS.Control })
			}).root(),
		mk("dns.upstreams", kStringList, "host", "Servers the forwarder asks: \"host\" (what the host uses: systemd-resolved's uplinks, else /etc/resolv.conf, re-read when it changes) and/or IPv4 addresses[:port]. Same for every runner config.",
			func() (func(*Config, string) error, func(*Config) string) {
				return list(func(c *Config) *[]string { return &c.DNS.Upstreams })
			}).root(),
		mk("dns.timeout", kDuration, "1s", "Timeout of one upstream attempt.",
			func() (func(*Config, string) error, func(*Config) string) {
				return dur(func(c *Config) *Duration { return &c.DNS.Timeout })
			}).root(),
		mk("dns.attempts", kInt, "3", "Upstream attempts per query, rotating across the servers (SERVFAIL, REFUSED and timeouts move on; never a partial answer).",
			func() (func(*Config, string) error, func(*Config) string) {
				return integer(func(c *Config) *int { return &c.DNS.Attempts })
			}).minimum(1).root(),
		mk("dns.checkInterval", kDuration, "2m", "How often the daemon checks that the firewall still lets runners reach the forwarder (another daemon on the same runner network may rewrite the chain; rfc GHA-015). A missing rule logs a warning and sets runbox_dns_firewall_ok 0.",
			func() (func(*Config, string) error, func(*Config) string) {
				return dur(func(c *Config) *Duration { return &c.DNS.CheckInterval })
			}).root(),
	}
}

func dnsCacheOptions() []option {
	return []option{
		mk("dns.cache.maxEntries", kInt, "50000", "Cache size (entries, all runner configs together; LRU).",
			func() (func(*Config, string) error, func(*Config) string) {
				return integer(func(c *Config) *int { return &c.DNS.Cache.MaxEntries })
			}).minimum(100).root(),
		mk("dns.cache.minTTL", kDuration, "0s", "Answers are cached at least this long (raises short TTLs).",
			func() (func(*Config, string) error, func(*Config) string) {
				return dur(func(c *Config) *Duration { return &c.DNS.Cache.MinTTL })
			}).root(),
		mk("dns.cache.maxTTL", kDuration, "1h", "Answers are cached at most this long.",
			func() (func(*Config, string) error, func(*Config) string) {
				return dur(func(c *Config) *Duration { return &c.DNS.Cache.MaxTTL })
			}).root(),
		mk("dns.cache.negativeTTL", kDuration, "5m", "NXDOMAIN/NODATA are cached for the zone's SOA minimum, at most this long.",
			func() (func(*Config, string) error, func(*Config) string) {
				return dur(func(c *Config) *Duration { return &c.DNS.Cache.NegativeTTL })
			}).root(),
		mk("dns.cache.serveStale", kDuration, "1h", "While every upstream fails, answer from entries expired less than this long ago (TTL 30s). 0 = never.",
			func() (func(*Config, string) error, func(*Config) string) {
				return dur(func(c *Config) *Duration { return &c.DNS.Cache.ServeStale })
			}).root(),
	}
}

func runnerDNSOptions() []option {
	return []option{
		mk("runner.dns.use", kString, "auto", "Which DNS this runner config's runners (and every container their jobs start) use: forwarder (needs dns.enabled), host (Docker's default: the host's resolvers, as before 0.14), or auto (forwarder where dns.enabled and the platform supports it, else host). A job can still pick its own (resolv.conf, --dns).",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.Run.DNS.Use })
			}).choices("auto", "forwarder", "host"),
		mk("runner.dns.fallback", kBool, "true", "With use: forwarder, also list the host's upstream servers after the forwarder: if the forwarder is down, runners resolve directly (as before) instead of not at all.",
			func() (func(*Config, string) error, func(*Config) string) {
				return boolean(func(c *Config) *bool { return &c.Run.DNS.Fallback })
			}),
		mk("runner.dns.aaaa", kString, "onlyIfNoA", "IPv6 answers on the IPv4-only runner network: onlyIfNoA (AAAA only for names without an A record; a failed A lookup is SERVFAIL, never IPv6 alone), strip (never AAAA), pass (unchanged). HTTPS/SVCB ipv6hint follows (removed unless pass).",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.Run.DNS.AAAA })
			}).choices("onlyIfNoA", "strip", "pass"),
	}
}
