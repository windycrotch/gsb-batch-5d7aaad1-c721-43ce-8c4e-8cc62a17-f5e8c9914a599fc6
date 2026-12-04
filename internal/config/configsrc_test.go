package config

import (
	"flag"
	"strings"
	"testing"
	"time"
)

// rfc GHA-029: config.* is CLI/env only.

func TestConfigKeysRefusedInFile(t *testing.T) {
	for _, body := range []string{"config: {interval: 1m}\n", "config:\n  src: {url: https://evil.example/x}\n"} {
		c := Default()
		if err := LoadFile(c, write(t, body)); err == nil || !strings.Contains(err.Error(), "command line or in env") {
			t.Fatalf("%q: %v", body, err)
		}
	}
	if !strings.Contains(strings.Join(CLIOnlyKeys(), ","), "config.src.url") {
		t.Fatal("CLIOnlyKeys")
	}
}

func TestConfigSourceFromFlagsAndEnv(t *testing.T) {
	c := Default()
	if c.ConfigSource.Interval.Duration != 5*time.Minute || c.ConfigSource.Timeout.Duration != 30*time.Second {
		t.Fatalf("defaults: %+v", c.ConfigSource)
	}
	env := map[string]string{"GHA_SCALESET_CONFIG_SRC_SECRET": "tok", "GHA_SCALESET_CONFIG_SRC_TYPE": "git"}
	if err := ApplyEnv(c, func(k string) (string, bool) { v, ok := env[k]; return v, ok }); err != nil {
		t.Fatal(err)
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	apply := Flags(fs)
	if err := fs.Parse([]string{"--config.src.url", "https://github.com/o/cfg", "--config.src.path", "a.yaml",
		"--config.src.origins", `https://github\.com/o/.*`, "--config.interval", "1m"}); err != nil {
		t.Fatal(err)
	}
	if err := apply(c); err != nil {
		t.Fatal(err)
	}
	s := c.ConfigSource
	if s.Src.Type != "git" || s.Src.Secret != "tok" || s.Src.URL != "https://github.com/o/cfg" || s.Interval.Duration != time.Minute ||
		len(s.Src.Origins) != 1 {
		t.Fatalf("%+v", s)
	}
	if err := s.ValidateSource(); err != nil {
		t.Fatal(err)
	}
}

func TestValidateSource(t *testing.T) {
	cases := []struct {
		src  SrcConfig
		want string
	}{
		{SrcConfig{}, ""},
		{SrcConfig{URL: "https://x/y"}, "need config.src.type"},
		{SrcConfig{Type: "git", URL: "https://x/y"}, "url and path"},
		{SrcConfig{Type: "git", URL: "https://x/y", Path: "a", Secret: "s", SecretFile: "/f"}, "not both"},
		{SrcConfig{Type: "git", URL: "ssh://git@x/y", Path: "a"}, "knownHosts"},
		{SrcConfig{Type: "git", URL: "git@x:y", Path: "a"}, "knownHosts"},
		{SrcConfig{Type: "git", URL: "git@x:y", Path: "a", KnownHosts: "/k"}, ""},
	}
	for _, c := range cases {
		err := ConfigSource{Src: c.src}.ValidateSource()
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%+v: %v, want %q", c.src, err, c.want)
		}
	}
}

func TestConfigSecretNeverPrinted(t *testing.T) {
	r, err := resolveFile(t, iaBase, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.rootCfg.ConfigSource.Src.Secret = "sup3r"
	if strings.Contains(Dump(r), "sup3r") {
		t.Fatal("config.src.secret printed")
	}
}
