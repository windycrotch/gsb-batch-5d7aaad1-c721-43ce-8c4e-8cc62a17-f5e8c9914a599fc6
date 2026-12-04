package config

import (
	"net/netip"
	"testing"
)

// rfc GHA-020: listen addresses default to auto (the runner network's gateway).
func TestParseListen(t *testing.T) {
	gw := netip.MustParseAddr("10.213.4.1")
	for in, want := range map[string]string{
		"auto":           "10.213.4.1:53",
		"auto:5353":      "10.213.4.1:5353",
		"10.213.0.1:53":  "10.213.0.1:53",
		"192.168.7.1:54": "192.168.7.1:54",
	} {
		l, err := ParseListen("dns.listen", in, DNSPort)
		if err != nil || l.Resolve(gw) != want {
			t.Errorf("%s -> %v %v, want %s", in, l.Resolve(gw), err, want)
		}
	}
	for _, bad := range []string{"", "auto:", "auto:0", "auto:x", "0.0.0.0:53", "gw:53", "[::1]:53", "10.213.0.1", "10.213.0.1:0"} {
		if _, err := ParseListen("dns.listen", bad, DNSPort); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestResolveListen(t *testing.T) {
	r := &Resolved{DNS: DNSConfig{Listen: "auto"}, RegistryCache: RegistryCacheConfig{Listen: "auto:15500"}}
	r.ResolveListen(netip.MustParseAddr("10.213.2.1"))
	if r.DNS.Listen != "10.213.2.1:53" || r.RegistryCache.Listen != "10.213.2.1:15500" {
		t.Fatalf("%s %s", r.DNS.Listen, r.RegistryCache.Listen)
	}
	r.ResolveListen(netip.MustParseAddr("10.213.9.1")) // explicit now: kept
	if r.DNS.Listen != "10.213.2.1:53" {
		t.Fatal(r.DNS.Listen)
	}
	if ListenHost("auto") != "" || ListenHost("10.213.2.1:53") != "10.213.2.1" {
		t.Fatal("ListenHost")
	}
}

func TestListenDefaultsAreAuto(t *testing.T) {
	r, err := resolveFile(t, gwBase+"registryCache: {enabled: true}\n", nil, nil)
	if err != nil || r.DNS.Listen != "auto" || r.RegistryCache.Listen != "auto" {
		t.Fatalf("defaults %q %q %v", r.DNS.Listen, r.RegistryCache.Listen, err)
	}
}
