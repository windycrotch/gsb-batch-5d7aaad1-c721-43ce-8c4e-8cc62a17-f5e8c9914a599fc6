package config

import (
	"errors"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// ConfigSource (rfc GHA-029): where the config document comes from and how
// often it is re-read. CLI/env only: a config document can't contain it
// (it can't redirect where it comes from or with what credentials), and
// it is never in the effective tree.
type ConfigSource struct {
	Interval Duration `yaml:"-"` // re-read period (0 = only at start and on SIGHUP)
	Timeout  Duration `yaml:"-"` // one fetch attempt
	Src      SrcConfig
}

// SrcConfig: a remote document (git first). Empty Type: the -config file.
type SrcConfig struct {
	Type, URL, Ref, Path, Identity, SecretFile, KnownHosts string
	// Secret: inline (env RUNBOX_CONFIG_SRC_SECRET); never printed.
	Secret  string
	Origins []string // allowed source URLs (regexes, anchored); default: URL only
}

func configSrcOptions() []option {
	s := func(key, desc string, p func(*Config) *string) option {
		return mk(key, kString, "", desc, func() (func(*Config, string) error, func(*Config) string) { return str(p) }).root().cliOnly()
	}
	return []option{
		mk("config.interval", kDuration, "5m", "How often the config is re-read (config.src, or the -config file without it) and applied in-process where possible (see \"Config reload\" in -h). 0 = only at start and on SIGHUP (systemctl reload). CLI/env only.",
			func() (func(*Config, string) error, func(*Config) string) {
				return dur(func(c *Config) *Duration { return &c.ConfigSource.Interval })
			}).root().cliOnly().minimum(0),
		mk("config.timeout", kDuration, "30s", "One config fetch attempt. CLI/env only.",
			func() (func(*Config, string) error, func(*Config) string) {
				return dur(func(c *Config) *Duration { return &c.ConfigSource.Timeout })
			}).root().cliOnly().minimum(0),
		s("config.src.type", "Remote config source (rfc GHA-029): git. Empty: the -config file. The fetched document is written to -config (atomically, 0600) and is the start fallback when the source is unreachable. CLI/env only.",
			func(c *Config) *string { return &c.ConfigSource.Src.Type }).choices("", "git"),
		s("config.src.url", "Repository: https://host/owner/repo, ssh://git@host/owner/repo or git@host:owner/repo. The fetched document may change it only within config.src.origins.",
			func(c *Config) *string { return &c.ConfigSource.Src.URL }),
		s("config.src.ref", "Branch or tag (default: the remote's default branch). The fetched document may change it (applied only after a fetch with it succeeds).",
			func(c *Config) *string { return &c.ConfigSource.Src.Ref }),
		s("config.src.path", "File in the repository, e.g. hosts/bbb-invoices/runbox.yaml. The fetched document may change it (applied only after a fetch with it succeeds).",
			func(c *Config) *string { return &c.ConfigSource.Src.Path }),
		s("config.src.identity", "HTTPS: user name (GitHub: any, e.g. x-access-token); SSH: user (default git).",
			func(c *Config) *string { return &c.ConfigSource.Src.Identity }),
		s("config.src.secretFile", "HTTPS token or SSH private key (PEM), as a file (root:root 0600). Or env RUNBOX_CONFIG_SRC_SECRET; set exactly one. Never from a fetched document.",
			func(c *Config) *string { return &c.ConfigSource.Src.SecretFile }),
		s("config.src.secret", "HTTPS token or SSH private key inline. Use env RUNBOX_CONFIG_SRC_SECRET (on the CLI it is visible in the process list). Never printed.",
			func(c *Config) *string { return &c.ConfigSource.Src.Secret }).secretValue(),
		s("config.src.knownHosts", "SSH: known_hosts file with the git host's key (required for ssh; no trust on first use).",
			func(c *Config) *string { return &c.ConfigSource.Src.KnownHosts }),
		mk("config.src.origins", kStringList, "", "Allowed source URLs as regular expressions, anchored (^...$), matched on the normalized URL (lowercase scheme/host, no default port, git@host:path as ssh://git@host/path). The fetched document may move config.src.url only within these. Empty: exactly config.src.url. CLI/env only, never from a document.",
			func() (func(*Config, string) error, func(*Config) string) {
				return list(func(c *Config) *[]string { return &c.ConfigSource.Src.Origins })
			}).root().cliOnly(),
	}
}

// cliOnly: the option can't be set in a config file (CLI/env only).
func (o option) cliOnly() option { o.cliOnlyKey = true; return o }

// CLIOnlyKeys: the options a config document must not contain.
func CLIOnlyKeys() []string {
	var out []string
	for _, o := range options {
		if o.cliOnlyKey {
			out = append(out, o.key)
		}
	}
	return out
}

// checkCLIOnly refuses a document setting a CLI/env-only key (config.*).
func checkCLIOnly(b []byte, path string) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil // the real decoder reports it
	}
	m := doc.Content[0]
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == "config" {
			return fmt.Errorf("%s: config.* (config source, interval, timeout) can only be set on the command line or in env (RUNBOX_CONFIG_*), not in a config file", path)
		}
	}
	return nil
}

// ValidateSource checks the config source settings (CLI/env).
func (c ConfigSource) ValidateSource() error {
	s := c.Src
	if s.Type == "" {
		if s.URL != "" || s.Path != "" {
			return errors.New("config.src.url/path need config.src.type (git)")
		}
		return nil
	}
	if s.URL == "" || s.Path == "" {
		return errors.New("config.src: url and path are required")
	}
	if s.Secret != "" && s.SecretFile != "" {
		return errors.New("config.src: set either secretFile or the secret (env RUNBOX_CONFIG_SRC_SECRET), not both")
	}
	if strings.HasPrefix(strings.ToLower(s.URL), "ssh://") || strings.Contains(s.URL, "@") && !strings.Contains(s.URL, "://") {
		if s.KnownHosts == "" {
			return errors.New("config.src: ssh needs config.src.knownHosts")
		}
	}
	return nil
}
