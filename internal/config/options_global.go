package config

// globalOptions: options for root-only daemon settings (user, firewall exceptions, logging).
func globalOptions() []option {
	return []option{
		mk("user", kString, "", "After the root setup phase (network, firewall, directories, disk images, slices), run as this user, keeping only the capabilities per-job volumes need (none without them). The user needs Docker access (docker group). \"\" = stay root.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.User })
			}).root(),
		mk("network.allow", kStringList, "", "Private destinations runners may reach despite the firewall: <ip|cidr>[:<port>[/tcp|/udp]] (no port = all ports, default tcp). Hostnames not accepted. Everything else about the network (subnet, bridge IP, bridge, DNS) is detected.",
			func() (func(*Config, string) error, func(*Config) string) {
				return list(func(c *Config) *[]string { return &c.Network.Allow })
			}).root(),
		mk("logLevel", kString, "info", "Log level.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.LogLevel })
			}).choices("debug", "info", "warn", "error").root(),
		mk("logFormat", kString, "text", "Log format.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.LogFormat })
			}).choices("text", "json").root(),
	}
}
