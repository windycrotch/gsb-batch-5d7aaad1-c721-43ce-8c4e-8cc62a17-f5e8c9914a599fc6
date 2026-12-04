package configuration

import "testing"

func TestNormalizeURL(t *testing.T) {
	cases := map[string]string{
		"https://GitHub.com/Org/Repo.git/":     "https://github.com/Org/Repo.git",
		"https://github.com:443/org/repo":      "https://github.com/org/repo",
		"https://x:secret@github.com/org/repo": "https://x@github.com/org/repo",
		"https://github.com/org/repo?a=b#frag": "https://github.com/org/repo",
		"git@github.com:org/repo.git":          "ssh://git@github.com/org/repo.git",
		"ssh://git@GitHub.com:22/org/repo.git": "ssh://git@github.com/org/repo.git",
		"ssh://git@git.example.com:2222/a/b":   "ssh://git@git.example.com:2222/a/b",
		"https://gitea.local:3000/a/b":         "https://gitea.local:3000/a/b",
	}
	for in, want := range cases {
		got, err := NormalizeURL(in)
		if err != nil || got != want {
			t.Errorf("NormalizeURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"file:///etc/passwd", "ftp://x/y", "https://", "not a url at all"} {
		if _, err := NormalizeURL(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if s := redact("https://u:pw@h/x"); s != "https://u@h/x" {
		t.Errorf("redact: %s", s)
	}
}

func TestOriginsDefaultIsBootstrapOnly(t *testing.T) {
	o, err := NewOrigins(nil, "https://github.com/bigbadbyte/cfg")
	if err != nil {
		t.Fatal(err)
	}
	if !o.Allows("https://GITHUB.com/bigbadbyte/cfg/") {
		t.Fatal("bootstrap (normalized) refused")
	}
	if o.Allows("https://github.com/bigbadbyte/other") {
		t.Fatal("default must allow nothing else")
	}
}

// Bypass attempts against a typical origin.
func TestOriginsBypassAttempts(t *testing.T) {
	o, err := NewOrigins([]string{`https://github\.com/bigbadbyte/[^/]+`, `ssh://git@github\.com/bigbadbyte/[^/]+`},
		"https://github.com/bigbadbyte/cfg")
	if err != nil {
		t.Fatal(err)
	}
	allowed := []string{
		"https://github.com/bigbadbyte/cfg2",
		"git@github.com:bigbadbyte/cfg2.git",
		"ssh://git@github.com:22/bigbadbyte/x",
		"HTTPS://GitHub.com/bigbadbyte/x",
	}
	refused := []string{
		"https://github.com/bigbadbyte.evil.com/x",         // suffix host
		"https://github.com.evil.com/bigbadbyte/x",         // host prefix
		"https://github.com/bigbadbyte/x/../../evil/repo",  // extra path (not [^/]+)
		"https://evil.com/https://github.com/bigbadbyte/x", // embedded
		"https://github.com@evil.com/bigbadbyte/x",         // userinfo trick: host is evil.com
		"https://github.com:8443/bigbadbyte/x",             // other port
		"git@evil.com:bigbadbyte/x",
		"http://github.com/bigbadbyte/x", // downgrade
		"file:///home/x",
	}
	for _, u := range allowed {
		if !o.Allows(u) {
			t.Errorf("refused %s", u)
		}
	}
	for _, u := range refused {
		if o.Allows(u) {
			t.Errorf("allowed %s", u)
		}
	}
}

func TestOriginsBootstrapMustMatch(t *testing.T) {
	if _, err := NewOrigins([]string{`https://gitlab\.com/.*`}, "https://github.com/x/y"); err == nil {
		t.Fatal("bootstrap outside the origins accepted")
	}
	if _, err := NewOrigins([]string{`(`}, "https://github.com/x/y"); err == nil {
		t.Fatal("bad regex accepted")
	}
	if _, err := NewOrigins(nil, "ftp://x/y"); err == nil {
		t.Fatal("bad bootstrap accepted")
	}
}
