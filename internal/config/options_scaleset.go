package config

// scalesetOptions: options for which CI pool a profile registers and how many runners.
func scalesetOptions() []option {
	return []option{
		mk("driver", kString, "github", "CI system this profile connects to. Each driver needs a matching runner image (contract label io.github.bigbadbyte.runbox.contract).",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.Driver })
			}).choices(Drivers...),
		mk("url", kString, "", "GitHub org (or repo/enterprise) URL the scale set is registered at, e.g. https://github.com/bigbadbyte.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.URL })
			}),
		mk("name", kString, "bbb-ci", "Scale set name. Unique within the runner group; always announced as a label.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.Name })
			}),
		mk("labels", kStringList, "self-hosted,linux,x64", "Extra labels announced to GitHub besides the name. A job is routed here when ALL its runs-on labels are in this set (case-insensitive). Changing labels recreates the scale set on restart (only when it has no runners). CLI: comma-separated; empty string clears.",
			func() (func(*Config, string) error, func(*Config) string) {
				return list(func(c *Config) *[]string { return &c.Labels })
			}),
		mk("runnerGroup", kString, "default", "Runner group the scale set belongs to (controls which repos may use it).",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.RunnerGroup })
			}),
		mk("minRunners", kInt, "0", "Idle runners kept warm. Target = min(maxRunners, minRunners + assigned jobs). At the root this is the floor for every profile: an aux profile may raise its own minRunners but not go below the root's. The sum of all active profiles' minRunners must fit within the root maxRunners.",
			func() (func(*Config, string) error, func(*Config) string) {
				return integer(func(c *Config) *int { return &c.MinRunners })
			}).minimum(0).floor(),
		mk("maxRunners", kInt, "4", "Maximum concurrent runner containers. At the root this is the server-wide cap: all profiles together never run more than this. An aux profile may lower its own maxRunners but not exceed the root's.",
			func() (func(*Config, string) error, func(*Config) string) {
				return integer(func(c *Config) *int { return &c.MaxRunners })
			}).minimum(1).ceiling(),
	}
}
