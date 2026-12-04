// Package config loads RepoHerder settings from environment variables. It has
// no side effects, which keeps it easy to test and keeps directory creation in
// the application entry point.
package config

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/desynkro/repoherder/internal/giturl"
)

// Root is one directory the container is allowed to clone into. Label is the
// host path shown in the UI when it differs from the container path.
type Root struct {
	Path  string
	Label string
}

// HostCredential is a username and token pair used only for one host.
type HostCredential struct {
	Username string
	Token    string
}

// Config is the complete runtime configuration.
type Config struct {
	DataDir           string
	Addr              string
	Roots             []Root
	CheckInterval     time.Duration
	GitTimeout        time.Duration
	MaxConcurrent     int
	HostCredentials   map[string]HostCredential
	AllowedHosts      []string
	EnvHosts          []string
	AllowPrivateHosts bool
	SecureCookies     bool
	PublicURL         string
}

// Load reads configuration through getenv. Passing os.Getenv in production and
// a map-backed function in tests keeps the loader pure.
func Load(getenv func(string) string) (Config, error) {
	dataDir, err := filepath.Abs(defaultString(getenv("REPOHERDER_DATA"), "data"))
	if err != nil {
		return Config{}, fmt.Errorf("resolve data directory: %w", err)
	}

	checkInterval, err := durationValue(getenv, "REPOHERDER_CHECK_INTERVAL", 15*time.Minute)
	if err != nil {
		return Config{}, err
	}
	if checkInterval < time.Minute {
		return Config{}, fmt.Errorf("REPOHERDER_CHECK_INTERVAL must be at least 1m")
	}

	gitTimeout, err := durationValue(getenv, "REPOHERDER_GIT_TIMEOUT", 5*time.Minute)
	if err != nil {
		return Config{}, err
	}
	if gitTimeout <= 0 {
		return Config{}, fmt.Errorf("REPOHERDER_GIT_TIMEOUT must be positive")
	}

	maxConcurrent, err := intValue(getenv, "REPOHERDER_MAX_CONCURRENT", 3)
	if err != nil {
		return Config{}, err
	}
	if maxConcurrent <= 0 {
		return Config{}, fmt.Errorf("REPOHERDER_MAX_CONCURRENT must be positive")
	}

	rawHosts := getenv("REPOHERDER_ALLOWED_HOSTS")
	envHosts := splitList(rawHosts)
	if len(envHosts) == 0 && strings.TrimSpace(rawHosts) != "" {
		return Config{}, fmt.Errorf("REPOHERDER_ALLOWED_HOSTS does not contain a host")
	}
	// The built-in public hosts are always allowed. The environment variable
	// and the web UI only add hosts; they never take the public ones away.
	envHosts = withoutBuiltIns(envHosts)
	allowedHosts := giturl.UniqueHosts(giturl.DefaultHosts, envHosts)

	hostCredentials, err := loadHostCredentials(getenv)
	if err != nil {
		return Config{}, err
	}

	allowPrivateHosts := false
	if raw := strings.TrimSpace(getenv("REPOHERDER_ALLOW_PRIVATE_HOSTS")); raw != "" {
		allowPrivateHosts, err = strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("REPOHERDER_ALLOW_PRIVATE_HOSTS must be true or false")
		}
	}

	roots, err := loadRoots(getenv("REPOHERDER_ROOTS"), dataDir, getenv)
	if err != nil {
		return Config{}, err
	}

	secureCookies := false
	if raw := strings.TrimSpace(getenv("REPOHERDER_SECURE_COOKIES")); raw != "" {
		secureCookies, err = strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("REPOHERDER_SECURE_COOKIES must be true or false")
		}
	}

	publicURL, err := publicURLValue(getenv("REPOHERDER_PUBLIC_URL"))
	if err != nil {
		return Config{}, err
	}

	return Config{
		DataDir:           dataDir,
		Addr:              defaultString(getenv("REPOHERDER_ADDR"), ":8080"),
		Roots:             roots,
		CheckInterval:     checkInterval,
		GitTimeout:        gitTimeout,
		MaxConcurrent:     maxConcurrent,
		HostCredentials:   hostCredentials,
		AllowedHosts:      allowedHosts,
		EnvHosts:          envHosts,
		AllowPrivateHosts: allowPrivateHosts,
		SecureCookies:     secureCookies,
		PublicURL:         publicURL,
	}, nil
}

// loadHostCredentials reads the dedicated public-host tokens plus the generic
// host=credential list used for self-hosted servers. A credential is either a
// bare token (used as the username, which Gitea/Forgejo accept) or
// username:token for GitLab-style hosts.
func loadHostCredentials(getenv func(string) string) (map[string]HostCredential, error) {
	credentials := make(map[string]HostCredential)

	add := func(host, username, token string) {
		host = strings.ToLower(strings.TrimSpace(host))
		token = strings.TrimSpace(token)
		if host == "" || token == "" {
			return
		}
		credentials[host] = HostCredential{Username: username, Token: token}
	}

	add("github.com", "x-access-token", getenv("REPOHERDER_GITHUB_TOKEN"))
	add("gitlab.com", "oauth2", getenv("REPOHERDER_GITLAB_TOKEN"))
	add("codeberg.org", "", getenv("REPOHERDER_CODEBERG_TOKEN"))

	raw := strings.TrimSpace(getenv("REPOHERDER_HOST_TOKENS"))
	if raw == "" {
		return credentials, nil
	}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		host, value, ok := strings.Cut(entry, "=")
		if !ok {
			return nil, fmt.Errorf("REPOHERDER_HOST_TOKENS entries must look like host=token or host=username:token")
		}
		host = strings.ToLower(strings.TrimSpace(host))
		value = strings.TrimSpace(value)
		if host == "" || value == "" {
			return nil, fmt.Errorf("REPOHERDER_HOST_TOKENS contains an empty host or token")
		}
		username, token, hasUser := strings.Cut(value, ":")
		if !hasUser {
			username = ""
			token = value
		}
		if token == "" {
			return nil, fmt.Errorf("REPOHERDER_HOST_TOKENS has no token for %s", host)
		}
		credentials[host] = HostCredential{Username: strings.TrimSpace(username), Token: token}
	}
	return credentials, nil
}

// publicURLValue validates the optional URL the browser uses to reach the UI.
// It is only the origin: scheme and host, with no path or query.
func publicURLValue(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}

	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("REPOHERDER_PUBLIC_URL must be a URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("REPOHERDER_PUBLIC_URL must use http or https")
	}
	if parsed.Host == "" || parsed.User != nil {
		return "", fmt.Errorf("REPOHERDER_PUBLIC_URL must contain a host")
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return "", fmt.Errorf("REPOHERDER_PUBLIC_URL must not contain a query or fragment")
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return "", fmt.Errorf("REPOHERDER_PUBLIC_URL must be an origin, not a path")
	}
	return strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host), nil
}

// DefaultRoot is the root selected when the operator does not choose one.
func (c Config) DefaultRoot() Root {
	if len(c.Roots) == 0 {
		return Root{}
	}
	return c.Roots[0]
}

func loadRoots(raw, dataDir string, getenv func(string) string) ([]Root, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		// Keep checkouts beside the data directory instead of inside it. With
		// the default ./data this puts them at ./repos in the project root.
		raw = filepath.Join(filepath.Dir(dataDir), "repos")
	}

	seen := make(map[string]bool)
	var roots []Root
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		absolute, err := filepath.Abs(item)
		if err != nil {
			return nil, fmt.Errorf("resolve storage root %q: %w", item, err)
		}
		absolute = filepath.Clean(absolute)
		if seen[absolute] {
			continue
		}
		seen[absolute] = true
		roots = append(roots, Root{Path: absolute})
	}
	if len(roots) == 0 {
		return nil, fmt.Errorf("REPOHERDER_ROOTS does not contain a storage root")
	}

	// The Compose file mounts up to five host directories at fixed container
	// paths. Only the slots with a host path configured become visible roots.
	for index := 1; index <= 5; index++ {
		hostPath := strings.TrimSpace(getenv(fmt.Sprintf("REPOHERDER_HOST_PATH_%d", index)))
		if hostPath == "" {
			continue
		}
		containerPath := fmt.Sprintf("/external/%d", index)
		if seen[containerPath] {
			continue
		}
		seen[containerPath] = true
		roots = append(roots, Root{Path: containerPath, Label: hostPath})
	}
	return roots, nil
}

func durationValue(getenv func(string) string, key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return fallback, nil
	}
	value, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be a duration such as 15m: %w", key, err)
	}
	return value, nil
}

func intValue(getenv func(string) string, key string, fallback int) (int, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be a whole number", key)
	}
	return value, nil
}

// withoutBuiltIns removes hosts that are already granted by the built-in
// list, including the www forms.
func withoutBuiltIns(hosts []string) []string {
	extras := make([]string, 0, len(hosts))
	for _, host := range hosts {
		if giturl.ContainsHost(host, giturl.DefaultHosts) {
			continue
		}
		extras = append(extras, host)
	}
	return extras
}

func splitList(raw string) []string {
	seen := make(map[string]bool)
	var values []string
	for _, item := range strings.Split(raw, ",") {
		item = strings.ToLower(strings.TrimSpace(item))
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		values = append(values, item)
	}
	return values
}

func defaultString(value, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	return value
}
