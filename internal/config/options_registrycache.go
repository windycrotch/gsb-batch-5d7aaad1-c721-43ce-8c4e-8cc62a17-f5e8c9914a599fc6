package config

import (
	"encoding/json"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// registrycacheOptions: the registry cache service (rfc GHA-006, GHA-010).
func registrycacheOptions() []option {
	return concat(cacheServiceOptions(), cacheStorageOptions(), cacheEvictionOptions(), cachePolicyOptions())
}

// cacheServiceOptions: where the registry cache runs.
func cacheServiceOptions() []option {
	return []option{
		mk("registryCache.enabled", kBool, "false", "Run pulls of runner.registries through the registry cache (runbox registry-cache, own service). Caches public and private images; a runner gets cached content only after the upstream registry accepted that runner's own credentials (rfc GHA-006).",
			func() (func(*Config, string) error, func(*Config) string) {
				return boolean(func(c *Config) *bool { return &c.RegistryCache.Enabled })
			}),
		mk("registryCache.listen", kString, "auto", "Address the registry cache listens on and runners reach. auto (default; auto:<port> for another port than 5500): the runner network's gateway IP, detected by the daemon and announced to the cache (rfc GHA-020). An explicit ip:port must be that IP (checked at start). Opened in the runner firewall.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.RegistryCache.Listen })
			}),
		mk("registryCache.control", kString, "/run/runbox-registry-cache/control.sock", "Unix socket between daemon and registry cache (runner registration). Never exposed to runners.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.RegistryCache.Control })
			}),
		mk("registryCache.dir", kString, "/srv/runbox/registry-cache", "Cache directory (owned by the registry cache user).",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.RegistryCache.Dir })
			}),
	}
}

// cacheStorageOptions: how big it may grow and on what.
func cacheStorageOptions() []option {
	return []option{
		mk("registryCache.storage.limit", kString, "", "Cache size limit, e.g. 50GiB, 512MiB; required with cap: hard (the disk image is exactly this size). Empty (cap: soft or image: none only): min(50 GiB, 30% of the filesystem, 50% of its free space at first start); the decision is logged.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.RegistryCache.Storage.Limit })
			}),
		mk("registryCache.storage.cap", kString, "hard", "hard: the cache lives on an ext4 image of exactly the limit (storage.image, default <dir>.img), so it can never use more disk; it also never stores beyond the limit (full = images pass through uncached). soft: plain directory, the sweeper enforces the limit.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.RegistryCache.Storage.Cap })
			}).choices("hard", "soft"),
		mk("registryCache.storage.preallocate", kBool, "false", "With the disk image (cap: hard): reserve the whole limit on disk up front (fallocate) instead of a sparse file.",
			func() (func(*Config, string) error, func(*Config) string) {
				return boolean(func(c *Config) *bool { return &c.RegistryCache.Storage.Preallocate })
			}),
		mk("registryCache.storage.image", kString, "", "With cap: hard, the ext4 image file holding the cache, loop-mounted at registryCache.dir on the host by runbox-registry-cache-storage.service (runbox registry-cache-storage, root) before the cache starts. Empty: <dir>.img. \"none\": plain directory (the limit is then only enforced by the cache itself, not by the filesystem). Grows online when the limit grows; shrinking is refused.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.RegistryCache.Storage.Image })
			}),
	}
}

// cacheEvictionOptions: what it evicts and when.
func cacheEvictionOptions() []option {
	return []option{
		mk("registryCache.eviction.strategy", kString, "lru", "What to evict above highWater: lru (least recently used), oldest (first stored), ttl (only entries older than maxAge).",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.RegistryCache.Eviction.Strategy })
			}).choices("lru", "oldest", "ttl"),
		mk("registryCache.eviction.highWater", kInt, "90", "Sweep when the cache exceeds this percent of the limit.",
			func() (func(*Config, string) error, func(*Config) string) {
				return integer(func(c *Config) *int { return &c.RegistryCache.Eviction.HighWater })
			}).minimum(1),
		mk("registryCache.eviction.lowWater", kInt, "80", "Sweep down to this percent of the limit.",
			func() (func(*Config, string) error, func(*Config) string) {
				return integer(func(c *Config) *int { return &c.RegistryCache.Eviction.LowWater })
			}).minimum(1),
		mk("registryCache.eviction.sweepInterval", kDuration, "5m", "How often the sweeper runs.",
			func() (func(*Config, string) error, func(*Config) string) {
				return dur(func(c *Config) *Duration { return &c.RegistryCache.Eviction.SweepInterval })
			}),
		mk("registryCache.eviction.maxAge", kDuration, "720h", "ttl strategy: entries older than this are evicted. Any strategy: layers no cached image refers to are removed after this long unused.",
			func() (func(*Config, string) error, func(*Config) string) {
				return dur(func(c *Config) *Duration { return &c.RegistryCache.Eviction.MaxAge })
			}),
		mk("registryCache.eviction.exclude", kStringList, "", "Regexes on <registry>/<repository> never evicted, e.g. ^docker\\.io/library/(alpine|busybox)$.",
			func() (func(*Config, string) error, func(*Config) string) {
				return list(func(c *Config) *[]string { return &c.RegistryCache.Eviction.Exclude })
			}),
	}
}

// cachePolicyOptions: outage behaviour, timeouts and per-image rules.
func cachePolicyOptions() []option {
	return []option{
		mk("registryCache.staleOnError", kBool, "true", "Keep jobs running while a registry is unreachable: serve cached images (public ones to any runner, private ones only to a runner that pulled them before). Never on 401/403/404.",
			func() (func(*Config, string) error, func(*Config) string) {
				return boolean(func(c *Config) *bool { return &c.RegistryCache.StaleOnError })
			}),
		mk("registryCache.staleMaxAge", kDuration, "168h", "With staleOnError: serve a cached image only if its last successful upstream check is newer than this.",
			func() (func(*Config, string) error, func(*Config) string) {
				return dur(func(c *Config) *Duration { return &c.RegistryCache.StaleMaxAge })
			}),
		mk("registryCache.rules", kRules, "", "Per-image rules (rfc GHA-010), first match on <registry>/<repo> wins; each overrides eviction.maxAge or sets eviction.pin, staleOnError, staleMaxAge, upstreamTimeout, or cache: false for matching images. YAML list in the file; on the CLI/env as JSON, e.g. --registryCache.rules='[{\"match\":\"^docker\\\\.io/\",\"eviction\":{\"maxAge\":\"7d\"}}]'.",
			func() (func(*Config, string) error, func(*Config) string) {
				return func(c *Config, v string) error {
						var rs []CacheRule
						if strings.TrimSpace(v) != "" {
							dec := yaml.NewDecoder(strings.NewReader(v))
							dec.KnownFields(true)
							if err := dec.Decode(&rs); err != nil {
								return fmt.Errorf("registryCache.rules: %w", err)
							}
						}
						c.RegistryCache.Rules = rs
						return nil
					}, func(c *Config) string {
						if len(c.RegistryCache.Rules) == 0 {
							return ""
						}
						b, _ := json.Marshal(c.RegistryCache.Rules)
						return string(b)
					}
			}),
		mk("registryCache.upstreamTimeout", kDuration, "30s", "Timeout for manifest requests to upstream registries (blob transfers: 30m).",
			func() (func(*Config, string) error, func(*Config) string) {
				return dur(func(c *Config) *Duration { return &c.RegistryCache.UpstreamTimeout })
			}),
	}
}
