package config

// credentialsOptions: options for GitHub App or token.
func credentialsOptions() []option {
	return []option{
		mk("app.clientID", kString, "", "GitHub App Client ID (Iv...) or numeric App ID. App needs Organization > Self-hosted runners: Read & write.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.App.ClientID })
			}),
		mk("app.installationID", kInt, "", "GitHub App installation ID (number in the installation settings URL).",
			func() (func(*Config, string) error, func(*Config) string) {
				return int64v(func(c *Config) *int64 { return &c.App.InstallationID })
			}),
		mk("app.privateKeyFile", kString, "", "Path to the GitHub App private key (PEM). Keep it root:root 0600.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.App.PrivateKeyFile })
			}),
		mk("app.privateKey", kString, "", "GitHub App private key inline (PEM text), instead of app.privateKeyFile; set exactly one. Prefer the file or env RUNBOX_APP_PRIVATEKEY: inline keys end up in config backups, and on the CLI in the process list. Never printed by -print-config.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.App.PrivateKey })
			}).secretValue(),
		mk("token", kString, "", "Personal access token alternative to the GitHub App (not recommended). Prefer env RUNBOX_TOKEN over the CLI.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.Token })
			}).secretValue(),
	}
}
