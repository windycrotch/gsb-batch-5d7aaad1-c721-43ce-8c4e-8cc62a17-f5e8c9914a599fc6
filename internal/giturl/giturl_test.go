package giturl_test

import (
	"net"
	"strings"
	"testing"

	"github.com/desynkro/repoherder/internal/giturl"
)

func TestParseGitHubURLs(t *testing.T) {
	allowed := []string{"github.com", "www.github.com"}

	cases := []struct {
		name  string
		input string
		url   string
		owner string
		repo  string
	}{
		{"plain", "https://github.com/owner/repo", "https://github.com/owner/repo", "owner", "repo"},
		{"dot git", "https://github.com/owner/repo.git", "https://github.com/owner/repo", "owner", "repo"},
		{"trailing slash", "https://github.com/owner/repo/", "https://github.com/owner/repo", "owner", "repo"},
		{"dot git and slash", "https://github.com/owner/repo.git/", "https://github.com/owner/repo", "owner", "repo"},
		{"www host", "https://www.github.com/owner/repo", "https://github.com/owner/repo", "owner", "repo"},
		{"no scheme", "github.com/owner/repo", "https://github.com/owner/repo", "owner", "repo"},
		{"whitespace", "  https://github.com/owner/repo  ", "https://github.com/owner/repo", "owner", "repo"},
		{"dashes and dots", "https://github.com/my-org/my.repo_name", "https://github.com/my-org/my.repo_name", "my-org", "my.repo_name"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := giturl.Parse(tc.input, allowed)
			if err != nil {
				t.Fatalf("Parse(%q) returned error: %v", tc.input, err)
			}
			if got.URL != tc.url || got.Owner != tc.owner || got.Name != tc.repo {
				t.Fatalf("Parse(%q) = %+v, want URL=%q owner=%q name=%q", tc.input, got, tc.url, tc.owner, tc.repo)
			}
			if got.Host != "github.com" {
				t.Fatalf("Parse(%q) host = %q, want github.com", tc.input, got.Host)
			}
		})
	}
}

func TestRejectsUnsafeURLs(t *testing.T) {
	allowed := []string{"github.com", "www.github.com"}

	bad := []string{
		"",
		"http://github.com/owner/repo",
		"https://gitlab.com/owner/repo",
		"https://github.com/owner/repo/tree/main",
		"https://github.com/owner/repo?tab=readme",
		"https://github.com/owner/repo#readme",
		"https://user@github.com/owner/repo",
		"https://user:pass@github.com/owner/repo",
		"https://github.com:443/owner/repo",
		"https://github.com/../repo",
		"https://github.com/owner/..",
		"https://github.com/owner/.",
		"https://github.com/owner",
		"https://github.com/owner/repo%2Fextra",
		"https://github.com/owner/repo%00",
		"https://github.com./owner/repo",
		"file:///tmp/repo",
		"git@github.com:owner/repo.git",
		"ssh://git@github.com/owner/repo",
		"git://github.com/owner/repo",
		"https://github.com/-owner/repo",
		"https://github.com/owner/-repo",
		"https://github.com/owner/repo\n",
	}

	for _, input := range bad {
		t.Run(input, func(t *testing.T) {
			if got, err := giturl.Parse(input, allowed); err == nil {
				t.Fatalf("Parse(%q) succeeded with %+v, want error", input, got)
			}
		})
	}
}

func TestParseGitLabNestedGroup(t *testing.T) {
	got, err := giturl.Parse("https://gitlab.com/group/subgroup/repo.git", giturl.DefaultHosts)
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	if got.Host != "gitlab.com" || got.Owner != "group/subgroup" || got.Name != "repo" {
		t.Fatalf("Parse = %+v", got)
	}
	if got.URL != "https://gitlab.com/group/subgroup/repo" {
		t.Fatalf("URL = %q", got.URL)
	}
}

func TestParseCodeberg(t *testing.T) {
	got, err := giturl.Parse("https://codeberg.org/owner/repo", giturl.DefaultHosts)
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	if got.Host != "codeberg.org" {
		t.Fatalf("Host = %q, want codeberg.org", got.Host)
	}
}

func TestParseSelfHostedWithPort(t *testing.T) {
	allowed := []string{"git.example.com:8443"}
	got, err := giturl.Parse("https://git.example.com:8443/owner/repo", allowed)
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	if got.Host != "git.example.com:8443" {
		t.Fatalf("Host = %q, want the port to be preserved", got.Host)
	}

	if _, err := giturl.Parse("https://git.example.com/owner/repo", allowed); err == nil {
		t.Fatal("Parse accepted a host without the configured port")
	}
}

func TestParseRejectsCopiedBranchViewOnNestedHost(t *testing.T) {
	allowed := []string{"git.example.com"}
	for _, input := range []string{
		"https://git.example.com/owner/repo/tree/main",
		"https://git.example.com/owner/repo/blob/main/file.go",
	} {
		if got, err := giturl.Parse(input, allowed); err == nil {
			t.Fatalf("Parse(%q) = %+v, want error", input, got)
		}
	}
}

func TestUnsupportedHostMessage(t *testing.T) {
	_, err := giturl.Parse("https://example.com/owner/repo", []string{"github.com"})
	if err == nil {
		t.Fatal("Parse accepted an unsupported host")
	}
	if !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("error = %q, want a \"not supported\" message", err)
	}
}

func TestParseRejectsLocalAddressesByDefault(t *testing.T) {
	for _, input := range []string{
		"https://127.0.0.1/owner/repo",
		"https://localhost/owner/repo",
		"https://10.0.0.5/owner/repo",
		"https://169.254.169.254/owner/repo",
	} {
		host := strings.TrimPrefix(strings.TrimPrefix(input, "https://"), "/")
		host = strings.Split(host, "/")[0]
		if _, err := giturl.Parse(input, []string{host}); err == nil {
			t.Fatalf("Parse(%q) accepted a local address", input)
		}
	}

	got, err := giturl.ParseWithOptions("https://127.0.0.1/owner/repo", giturl.Options{
		AllowedHosts: []string{"127.0.0.1"},
		AllowPrivate: true,
	})
	if err != nil {
		t.Fatalf("ParseWithOptions with AllowPrivate returned error: %v", err)
	}
	if got.Host != "127.0.0.1" {
		t.Fatalf("Host = %q", got.Host)
	}
}

func TestValidateHostEntry(t *testing.T) {
	valid := map[string]string{
		"Git.Example.com":      "git.example.com",
		" git.example.com ":    "git.example.com",
		"git.example.com:8443": "git.example.com:8443",
	}
	for input, want := range valid {
		got, err := giturl.ValidateHostEntry(input, false)
		if err != nil {
			t.Fatalf("ValidateHostEntry(%q) returned error: %v", input, err)
		}
		if got != want {
			t.Fatalf("ValidateHostEntry(%q) = %q, want %q", input, got, want)
		}
	}

	bad := []string{
		"",
		"https://git.example.com",
		"git.example.com/path",
		"git.example.com?x=1",
		"user@git.example.com",
		"git.example.com:0",
		"git.example.com:70000",
		"git.example.com:abc",
		"localhost",
		"127.0.0.1",
	}
	for _, input := range bad {
		if got, err := giturl.ValidateHostEntry(input, false); err == nil {
			t.Fatalf("ValidateHostEntry(%q) = %q, want error", input, got)
		}
	}

	if got, err := giturl.ValidateHostEntry("127.0.0.1", true); err != nil || got != "127.0.0.1" {
		t.Fatalf("ValidateHostEntry private with opt-in = %q, %v", got, err)
	}
}

func TestUniqueHosts(t *testing.T) {
	got := giturl.UniqueHosts(
		[]string{"GitHub.com", "gitlab.com"},
		[]string{"github.com", "", " git.example.com "},
	)
	want := []string{"github.com", "gitlab.com", "git.example.com"}
	if len(got) != len(want) {
		t.Fatalf("UniqueHosts = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("UniqueHosts = %v, want %v", got, want)
		}
	}
	if !giturl.ContainsHost("GITHUB.COM", got) {
		t.Fatal("ContainsHost did not match case-insensitively")
	}
}

func TestResolveHostBlocksPrivateAddresses(t *testing.T) {
	restore := giturl.SetLookupIPForTest(func(string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("10.0.0.5")}, nil
	})
	defer restore()

	if err := giturl.ResolveHost("git.example.com", false); err == nil {
		t.Fatal("ResolveHost accepted a private address")
	}
	if err := giturl.ResolveHost("git.example.com", true); err != nil {
		t.Fatalf("ResolveHost with AllowPrivate returned error: %v", err)
	}
}

func TestResolveHostAllowsPublicAddresses(t *testing.T) {
	restore := giturl.SetLookupIPForTest(func(string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	})
	defer restore()

	if err := giturl.ResolveHost("git.example.com", false); err != nil {
		t.Fatalf("ResolveHost returned error: %v", err)
	}
}

func TestResolveHostSkipsKnownPublicHosts(t *testing.T) {
	called := false
	restore := giturl.SetLookupIPForTest(func(string) ([]net.IP, error) {
		called = true
		return nil, nil
	})
	defer restore()

	if err := giturl.ResolveHost("github.com", false); err != nil {
		t.Fatalf("ResolveHost returned error: %v", err)
	}
	if called {
		t.Fatal("ResolveHost looked up a built-in public host")
	}
}

func TestHonorsAllowedHosts(t *testing.T) {
	if _, err := giturl.Parse("https://github.com/owner/repo", []string{"git.example.com"}); err == nil {
		t.Fatal("Parse accepted github.com when it was not in the allowlist")
	}

	got, err := giturl.Parse("https://git.example.com/owner/repo", []string{"git.example.com"})
	if err != nil {
		t.Fatalf("Parse rejected an allowed host: %v", err)
	}
	if got.Host != "git.example.com" {
		t.Fatalf("host = %q, want git.example.com", got.Host)
	}
}
