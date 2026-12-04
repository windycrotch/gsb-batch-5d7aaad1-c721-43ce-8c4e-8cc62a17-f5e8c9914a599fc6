package config_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/desynkro/repoherder/internal/config"
)

func env(values map[string]string) func(string) string {
	return func(key string) string {
		return values[key]
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := config.Load(env(nil))
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}

	if !filepath.IsAbs(cfg.DataDir) || filepath.Base(cfg.DataDir) != "data" {
		t.Fatalf("DataDir = %q, want an absolute path ending in data", cfg.DataDir)
	}
	if cfg.Addr != ":8080" {
		t.Fatalf("Addr = %q, want :8080", cfg.Addr)
	}
	if cfg.CheckInterval != 15*time.Minute {
		t.Fatalf("CheckInterval = %v, want 15m", cfg.CheckInterval)
	}
	if cfg.GitTimeout != 5*time.Minute {
		t.Fatalf("GitTimeout = %v, want 5m", cfg.GitTimeout)
	}
	if cfg.MaxConcurrent != 3 {
		t.Fatalf("MaxConcurrent = %d, want 3", cfg.MaxConcurrent)
	}
	if len(cfg.Roots) != 1 {
		t.Fatalf("Roots = %+v, want one default root", cfg.Roots)
	}
	wantRoot := filepath.Join(filepath.Dir(cfg.DataDir), "repos")
	if cfg.Roots[0].Path != wantRoot {
		t.Fatalf("default root = %q, want %q", cfg.Roots[0].Path, wantRoot)
	}
	for _, host := range []string{"github.com", "www.github.com", "gitlab.com", "www.gitlab.com", "codeberg.org", "www.codeberg.org"} {
		if !contains(cfg.AllowedHosts, host) {
			t.Fatalf("AllowedHosts = %v, missing %s", cfg.AllowedHosts, host)
		}
	}
	if len(cfg.EnvHosts) != 0 {
		t.Fatalf("EnvHosts = %v, want none by default", cfg.EnvHosts)
	}
	if cfg.AllowPrivateHosts {
		t.Fatal("AllowPrivateHosts should default to false")
	}
	if len(cfg.HostCredentials) != 0 {
		t.Fatalf("HostCredentials = %v, want none by default", cfg.HostCredentials)
	}
	if cfg.SecureCookies {
		t.Fatal("SecureCookies should default to false")
	}
	if cfg.PublicURL != "" {
		t.Fatalf("PublicURL = %q, want empty", cfg.PublicURL)
	}
}

func TestLoadExtraHostsAreAdditive(t *testing.T) {
	cfg, err := config.Load(env(map[string]string{
		"REPOHERDER_ALLOWED_HOSTS": "git.example.com,gitlab.com,git.lan:8443",
	}))
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}

	for _, host := range []string{"github.com", "gitlab.com", "codeberg.org", "git.example.com", "git.lan:8443"} {
		if !contains(cfg.AllowedHosts, host) {
			t.Fatalf("AllowedHosts = %v, missing %s", cfg.AllowedHosts, host)
		}
	}
	if !contains(cfg.EnvHosts, "git.example.com") || !contains(cfg.EnvHosts, "git.lan:8443") {
		t.Fatalf("EnvHosts = %v, want the two extra hosts", cfg.EnvHosts)
	}
	if contains(cfg.EnvHosts, "gitlab.com") {
		t.Fatalf("EnvHosts = %v, should not repeat a built-in host", cfg.EnvHosts)
	}
}

func TestLoadHostCredentials(t *testing.T) {
	cfg, err := config.Load(env(map[string]string{
		"REPOHERDER_GITHUB_TOKEN":   "gh-token",
		"REPOHERDER_GITLAB_TOKEN":   "gl-token",
		"REPOHERDER_CODEBERG_TOKEN": "cb-token",
		"REPOHERDER_HOST_TOKENS":    "git.example.com=user:secret,git.lan=bare-token",
	}))
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}

	github := cfg.HostCredentials["github.com"]
	if github.Username != "x-access-token" || github.Token != "gh-token" {
		t.Fatalf("github credential = %+v", github)
	}
	gitlab := cfg.HostCredentials["gitlab.com"]
	if gitlab.Username != "oauth2" || gitlab.Token != "gl-token" {
		t.Fatalf("gitlab credential = %+v", gitlab)
	}
	codeberg := cfg.HostCredentials["codeberg.org"]
	if codeberg.Username != "" || codeberg.Token != "cb-token" {
		t.Fatalf("codeberg credential = %+v", codeberg)
	}
	selfHosted := cfg.HostCredentials["git.example.com"]
	if selfHosted.Username != "user" || selfHosted.Token != "secret" {
		t.Fatalf("self-hosted credential = %+v", selfHosted)
	}
	bare := cfg.HostCredentials["git.lan"]
	if bare.Username != "" || bare.Token != "bare-token" {
		t.Fatalf("bare credential = %+v", bare)
	}
}

func TestLoadRejectsMalformedHostTokens(t *testing.T) {
	for _, value := range []string{"git.example.com", "=token", "git.example.com=", "host=user:"} {
		if _, err := config.Load(env(map[string]string{"REPOHERDER_HOST_TOKENS": value})); err == nil {
			t.Fatalf("Load accepted REPOHERDER_HOST_TOKENS=%q", value)
		}
	}
}

func TestLoadAllowPrivateHosts(t *testing.T) {
	cfg, err := config.Load(env(map[string]string{"REPOHERDER_ALLOW_PRIVATE_HOSTS": "true"}))
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if !cfg.AllowPrivateHosts {
		t.Fatal("AllowPrivateHosts = false, want true")
	}

	if _, err := config.Load(env(map[string]string{"REPOHERDER_ALLOW_PRIVATE_HOSTS": "maybe"})); err == nil {
		t.Fatal("Load accepted an invalid boolean")
	}
}

func TestLoadPublicURL(t *testing.T) {
	cases := map[string]string{
		"http://localhost:8080":        "http://localhost:8080",
		"https://Repo.Example.com/":    "https://repo.example.com",
		"https://repo.example.com:443": "https://repo.example.com:443",
	}
	for input, want := range cases {
		cfg, err := config.Load(env(map[string]string{"REPOHERDER_PUBLIC_URL": input}))
		if err != nil {
			t.Fatalf("Load(%q) returned error: %v", input, err)
		}
		if cfg.PublicURL != want {
			t.Fatalf("PublicURL = %q, want %q", cfg.PublicURL, want)
		}
	}

	bad := []string{
		"ftp://repo.example.com",
		"https://repo.example.com/path",
		"https://repo.example.com?x=1",
		"https://repo.example.com#fragment",
		"https://user@repo.example.com",
		"repo.example.com",
	}
	for _, input := range bad {
		if _, err := config.Load(env(map[string]string{"REPOHERDER_PUBLIC_URL": input})); err == nil {
			t.Fatalf("Load accepted invalid public URL %q", input)
		}
	}
}

func TestLoadExternalRoots(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Load(env(map[string]string{
		"REPOHERDER_DATA":        filepath.Join(dir, "data"),
		"REPOHERDER_HOST_PATH_1": "/mnt/games",
		"REPOHERDER_HOST_PATH_2": "/mnt/projects",
		"REPOHERDER_HOST_PATH_3": "",
		"REPOHERDER_HOST_PATH_4": "",
		"REPOHERDER_HOST_PATH_5": "",
	}))
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}

	if len(cfg.Roots) != 3 {
		t.Fatalf("Roots = %+v, want 3", cfg.Roots)
	}
	if cfg.Roots[1].Path != "/external/1" || cfg.Roots[1].Label != "/mnt/games" {
		t.Fatalf("external root 1 = %+v", cfg.Roots[1])
	}
	if cfg.Roots[2].Path != "/external/2" || cfg.Roots[2].Label != "/mnt/projects" {
		t.Fatalf("external root 2 = %+v", cfg.Roots[2])
	}
}

func TestLoadRoots(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Load(env(map[string]string{
		"REPOHERDER_DATA":  filepath.Join(dir, "data"),
		"REPOHERDER_ROOTS": filepath.Join(dir, "repos") + ", " + filepath.Join(dir, "projects") + ",",
	}))
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}

	if len(cfg.Roots) != 2 {
		t.Fatalf("Roots = %+v, want two", cfg.Roots)
	}
	if cfg.Roots[0].Path != filepath.Join(dir, "repos") {
		t.Fatalf("first root = %q", cfg.Roots[0].Path)
	}
	if cfg.Roots[1].Path != filepath.Join(dir, "projects") {
		t.Fatalf("second root = %q", cfg.Roots[1].Path)
	}
}

func TestLoadSecureCookies(t *testing.T) {
	cfg, err := config.Load(env(map[string]string{"REPOHERDER_SECURE_COOKIES": "true"}))
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if !cfg.SecureCookies {
		t.Fatal("SecureCookies = false, want true")
	}

	if _, err := config.Load(env(map[string]string{"REPOHERDER_SECURE_COOKIES": "sometimes"})); err == nil {
		t.Fatal("Load accepted an invalid boolean")
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	cases := map[string]map[string]string{
		"bad interval":     {"REPOHERDER_CHECK_INTERVAL": "soon"},
		"short interval":   {"REPOHERDER_CHECK_INTERVAL": "30s"},
		"zero timeout":     {"REPOHERDER_GIT_TIMEOUT": "0s"},
		"bad timeout":      {"REPOHERDER_GIT_TIMEOUT": "nope"},
		"zero workers":     {"REPOHERDER_MAX_CONCURRENT": "0"},
		"bad workers":      {"REPOHERDER_MAX_CONCURRENT": "many"},
		"negative workers": {"REPOHERDER_MAX_CONCURRENT": "-1"},
		"empty hosts":      {"REPOHERDER_ALLOWED_HOSTS": " , "},
	}

	for name, values := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := config.Load(env(values)); err == nil {
				t.Fatalf("Load(%v) succeeded, want error", values)
			}
		})
	}
}

func contains(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
