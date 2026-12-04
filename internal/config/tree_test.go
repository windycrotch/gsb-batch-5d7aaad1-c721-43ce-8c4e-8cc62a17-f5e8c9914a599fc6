package config

import (
	"strings"
	"testing"
)

func TestResolvedTree(t *testing.T) {
	body := iaBase + "maxRunners: 3\nrunner: {imageAuth: {username: bot, password: s3cr3t}}\nlogLevel: debug\n" +
		"aux:\n  b:\n    url: https://github.com/x\n    name: b\n    maxRunners: 2\n"
	r, err := resolveFile(t, body, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr := r.Tree()
	get := func(path string) string {
		var cur any = tr
		for _, p := range strings.Split(path, ".") {
			m, ok := cur.(map[string]any)
			if !ok {
				return "<none>"
			}
			cur = m[p]
		}
		s, _ := cur.(string)
		return s
	}
	for k, want := range map[string]string{
		"logLevel": "debug", "global.maxRunners": "3",
		"profiles.default.maxRunners": "3", "profiles.b.maxRunners": "2",
		"profiles.b.runner.imageAuth.username": "bot", "profiles.default.url": "https://github.com/x",
	} {
		if got := get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	pw := get("profiles.default.runner.imageAuth.password")
	if !strings.HasPrefix(pw, "sha256:") || strings.Contains(pw, "s3cr3t") {
		t.Fatalf("secret in tree: %q", pw)
	}
	if !IsSecretKey("profiles.default.runner.imageAuth.password") || !IsSecretKey("token") || IsSecretKey("profiles.b.maxRunners") {
		t.Fatal("IsSecretKey")
	}
	if _, ok := tr["config"]; ok {
		t.Fatal("config.* (the source settings) must not be in the effective tree")
	}
	if itoa(-12) != "-12" || itoa(0) != "0" {
		t.Fatal("itoa")
	}
}
