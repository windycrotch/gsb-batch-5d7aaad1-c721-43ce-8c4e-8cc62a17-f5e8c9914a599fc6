package config

// Runner name prefixes (runner.namePrefix and its defaults).

// defaultNamePrefix: rbx-<scale set>- (root) or rbx-<profile>- (aux).
func (c *Config) defaultNamePrefix(profile string) string { return namePrefix("rbx-", c.Name, profile) }

// LegacyNamePrefix is the default prefix runners had up to 0.23.0
// (gha-...), so leftovers of runners started before an upgrade are found
// too; "" when runner.namePrefix was set explicitly (rfc RBX-001).
func (c *Config) LegacyNamePrefix(profile string) string {
	if c.Run.NamePrefix != c.defaultNamePrefix(profile) {
		return ""
	}
	return namePrefix("gha-", c.Name, profile)
}

func namePrefix(pre, name, profile string) string {
	if profile == DefaultProfile {
		return pre + name + "-"
	}
	return pre + profile + "-"
}
