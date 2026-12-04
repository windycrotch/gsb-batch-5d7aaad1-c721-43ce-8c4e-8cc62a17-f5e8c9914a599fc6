package config

import (
	"strings"
	"testing"
	"time"
)

// rfc GHA-018: forwarder on by default, runners use it, onlyIfNoA, fallback.
func TestDNSDefaults(t *testing.T) {
	r, err := resolveFile(t, gwBase, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	d := r.DNS
	if !d.Enabled || d.Listen != "auto" || d.Control != "/run/runbox-dns/control.sock" || strings.Join(d.Upstreams, ",") != "host" ||
		d.Timeout.Duration != time.Second || d.Attempts != 3 || d.Cache.MaxEntries != 50000 || d.Cache.ServeStale.Duration != time.Hour ||
		d.CheckInterval.Duration != 2*time.Minute {
		t.Fatalf("defaults: %+v", d)
	}
	rd := profile(t, r, "default").Run.DNS
	if rd.Use != "forwarder" || !rd.Fallback || rd.AAAA != "onlyIfNoA" || !profile(t, r, "default").Run.UsesForwarder() {
		t.Fatalf("runner defaults: %+v", rd)
	}
}

// Per runner config: use, fallback, aaaa; dns.* is root only.
func TestDNSPerProfile(t *testing.T) {
	r, err := resolveFile(t, gwBase+`dns: {upstreams: [host, 9.9.9.9]}
runner: {dns: {aaaa: strip}}
aux:
  gloss:
    url: https://github.com/gloss
    runner: {dns: {use: host}}
  acme:
    url: https://github.com/acme
    runner: {dns: {aaaa: pass, fallback: false}}
`, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if d := profile(t, r, "default").Run.DNS; d.AAAA != "strip" || d.Use != "forwarder" {
		t.Fatalf("root %+v", d)
	}
	if g := profile(t, r, "gloss").Run.DNS; g.Use != "host" || g.AAAA != "strip" {
		t.Fatalf("gloss inherits aaaa, overrides use: %+v", g)
	}
	if a := profile(t, r, "acme").Run.DNS; a.AAAA != "pass" || a.Fallback {
		t.Fatalf("acme %+v", a)
	}
	if strings.Join(r.DNS.Upstreams, ",") != "host,9.9.9.9" {
		t.Fatalf("upstreams %v", r.DNS.Upstreams)
	}
}

func TestDNSValidation(t *testing.T) {
	cases := map[string]string{
		"hostname upstream":        `dns: {upstreams: [dns.google]}`,
		"loopback upstream":        `dns: {upstreams: [127.0.0.53]}`,
		"ipv6 upstream":            `dns: {upstreams: ['2001:db8::1']}`,
		"no upstreams":             `dns: {upstreams: []}`,
		"listen on all interfaces": `dns: {listen: "0.0.0.0:53"}`,
		"listen not ip:port":       `dns: {listen: "gw:53"}`,
		"relative control":         `dns: {control: ctl.sock}`,
		"forwarder but disabled":   "dns: {enabled: false}\nrunner: {dns: {use: forwarder}}",
		"bad aaaa":                 `runner: {dns: {aaaa: maybe}}`,
		"bad use":                  `runner: {dns: {use: elsewhere}}`,
		"timeout too short":        `dns: {timeout: 10ms}`,
		"maxTTL < minTTL":          `dns: {cache: {minTTL: 2h, maxTTL: 1h}}`,
		"dns key in a profile":     "aux:\n  acme:\n    url: https://github.com/acme\n    dns: {timeout: 2s}",
		"interval too short":       `dns: {checkInterval: 1s}`,
	}
	for name, extra := range cases {
		if _, err := resolveFile(t, gwBase+extra+"\n", nil, nil); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	// disabled forwarder: auto (default) falls back to host
	r, err := resolveFile(t, gwBase+"dns: {enabled: false}\n", nil, nil)
	if err != nil || profile(t, r, "default").Run.DNS.Use != "host" {
		t.Errorf("dns off + auto: want host, got %v", err)
	}
}

// Off Linux (macOS driving a VM's Docker) the forwarder can't sit on the
// runner bridge: auto becomes host, an explicit forwarder is refused at load.
func TestDNSPlatform(t *testing.T) {
	load := func(body string) *Config {
		c := Default()
		if err := LoadFile(c, write(t, gwBase+body)); err != nil {
			t.Fatal(err)
		}
		return c
	}
	r, err := ResolveFor(CapabilitiesFor("darwin"), load(""), nil, nil)
	if err != nil || r.Profiles[0].Run.DNS.Use != "host" {
		t.Fatalf("darwin + auto: want host, got %v", err)
	}
	if _, err := ResolveFor(CapabilitiesFor("darwin"), load("runner: {dns: {use: forwarder}}\n"), nil, nil); err == nil || !strings.Contains(err.Error(), "runner.dns.use") {
		t.Fatalf("darwin + explicit forwarder must be refused: %v", err)
	}
}
