package config

import (
	"flag"
	"strings"
	"testing"
	"time"
)

const gwBase = `url: https://github.com/bigbadbyte
app: {clientID: Iv1.x, installationID: 1, privateKeyFile: KEY}
`

func TestRegistryCacheDefaultsAndRegistries(t *testing.T) {
	r, err := resolveFile(t, gwBase+`registryCache: {enabled: true}
runner: {registries: [docker.io, ghcr.io]}
aux:
  acme:
    url: https://github.com/acme-corp
    runner: {registries: ~}
`, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	g := r.RegistryCache
	if !g.Enabled || g.Listen != "auto" || g.Dir != "/srv/runbox/registry-cache" || g.Storage.Cap != "hard" ||
		g.Eviction.Strategy != "lru" || g.Eviction.HighWater != 90 || g.Eviction.LowWater != 80 {
		t.Fatalf("defaults: %+v", g)
	}
	if d := profile(t, r, "default"); strings.Join(d.Run.Registries, ",") != "docker.io,ghcr.io" {
		t.Fatalf("root registries: %v", d.Run.Registries)
	}
	if a := profile(t, r, "acme"); len(a.Run.Registries) != 0 {
		t.Fatalf("acme opted out with ~ but has %v", a.Run.Registries)
	}
}

func TestRegistryCacheValidation(t *testing.T) {
	cases := map[string]string{
		"registries without registry cache": `runner: {registries: [ghcr.io]}`,
		"registries + registryMirror":       "registryCache: {enabled: true}\nrunner: {registries: [ghcr.io], registryMirror: 'http://10.213.0.1:5000'}",
		"bad registry name":                 "registryCache: {enabled: true}\nrunner: {registries: ['https://ghcr.io']}",
		"duplicate registry":                "registryCache: {enabled: true}\nrunner: {registries: [ghcr.io, GHCR.io]}",
		"listen on all interfaces":          `registryCache: {enabled: true, listen: "0.0.0.0:5500"}`,
		"listen not ip:port":                `registryCache: {enabled: true, listen: "cache:5500"}`,
		"listen auto bad port":              `registryCache: {enabled: true, listen: "auto:x"}`,
		"relative dir":                      `registryCache: {enabled: true, dir: cache}`,
		"bad limit":                         `registryCache: {enabled: true, storage: {limit: lots}}`,
		"bad cap":                           `registryCache: {enabled: true, storage: {cap: maybe}}`,
		"image needs hard cap":              `registryCache: {enabled: true, storage: {cap: soft, image: /srv/c.img}}`,
		"water marks":                       `registryCache: {enabled: true, eviction: {highWater: 70, lowWater: 80}}`,
		"strategy":                          `registryCache: {enabled: true, eviction: {strategy: random}}`,
		"bad exclude regex":                 `registryCache: {enabled: true, eviction: {exclude: ['(']}}`,
		"sweep too often":                   `registryCache: {enabled: true, eviction: {sweepInterval: 1s}}`,
		"anonymous without registry cache":  `registryCache: {anonymous: {docker.io: {usernameFile: /a, passwordFile: /b}}}`,
		"anonymous relative files":          `registryCache: {enabled: true, anonymous: {docker.io: {usernameFile: a, passwordFile: b}}}`,
		"registryCache key in a profile":    "registryCache: {enabled: true}\naux:\n  acme:\n    url: https://github.com/acme\n    registryCache: {enabled: false}",
	}
	for name, extra := range cases {
		if _, err := resolveFile(t, gwBase+extra+"\n", nil, nil); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	// valid: everything set
	if _, err := resolveFile(t, gwBase+`registryCache:
  enabled: true
  listen: 10.213.0.1:5500
  storage: {limit: 80GiB, cap: hard, image: /srv/gha/registry-cache.img, preallocate: true}
  eviction: {strategy: ttl, highWater: 95, lowWater: 60, sweepInterval: 1m, maxAge: 48h, exclude: ['^docker\.io/library/']}
runner: {registries: [docker.io, 123456789012.dkr.ecr.eu-west-1.amazonaws.com, 10.0.0.5:5000]}
`, nil, nil); err != nil {
		t.Fatalf("valid registryCache config rejected: %v", err)
	}
}

func TestRegistryCacheViaFlagsAndEnv(t *testing.T) {
	c := Default()
	if err := LoadFile(c, write(t, gwBase)); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"GHA_SCALESET_REGISTRYCACHE_ENABLED": "true", "GHA_SCALESET_RUNNER_REGISTRIES": "ghcr.io,quay.io"}
	if err := ApplyEnv(c, func(k string) (string, bool) { v, ok := env[k]; return v, ok }); err != nil {
		t.Fatal(err)
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	apply := Flags(fs)
	if err := fs.Parse([]string{"--registryCache.storage.limit", "10GiB", "--registryCache.eviction.strategy", "oldest"}); err != nil {
		t.Fatal(err)
	}
	if err := apply(c); err != nil {
		t.Fatal(err)
	}
	r, err := Resolve(c, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !r.RegistryCache.Enabled || r.RegistryCache.Storage.Limit != "10GiB" || r.RegistryCache.Eviction.Strategy != "oldest" ||
		strings.Join(profile(t, r, "default").Run.Registries, ",") != "ghcr.io,quay.io" {
		t.Fatalf("env/flags not applied: %+v %v", r.RegistryCache, profile(t, r, "default").Run.Registries)
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"": 0, "1500": 1500, "50GiB": 50 << 30, "10G": 10e9, "512MiB": 512 << 20} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v", in, got, err)
		}
	}
	if _, err := ParseSize("-1G"); err == nil {
		t.Error("negative size accepted")
	}
}

func TestResolveWithoutSecretsNeverReadsAppKey(t *testing.T) {
	c := Default()
	body := "url: https://github.com/bigbadbyte\napp: {clientID: Iv1.x, installationID: 1, privateKeyFile: /nonexistent/app.pem}\n" +
		"registryCache: {enabled: true}\nrunner: {registries: [ghcr.io]}\n"
	if err := LoadFile(c, write(t, body)); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(c, nil, nil); err == nil {
		t.Fatal("daemon mode must fail on an unreadable key")
	}
	c = Default()
	_ = LoadFile(c, write(t, body))
	r, err := ResolveWithoutSecrets(c, nil, nil)
	if err != nil {
		t.Fatalf("registry cache mode must not need the App key: %v", err)
	}
	if k := profile(t, r, "default").App.PrivateKey; strings.Contains(k, "BEGIN RSA") || !strings.Contains(k, "not read") {
		t.Fatalf("registry cache mode got a key: %q", k)
	}
}

func TestCacheImagePath(t *testing.T) {
	cases := []struct {
		cap, image, want string
	}{
		{"hard", "", "/srv/gha/registry-cache.img"},
		{"hard", "/data/c.img", "/data/c.img"},
		{"hard", "none", ""},
		{"soft", "", ""},
	}
	for _, c := range cases {
		g := RegistryCacheConfig{Dir: "/srv/gha/registry-cache/", Storage: CacheStorage{Cap: c.cap, Image: c.image}}
		if got := g.ImagePath(); got != c.want {
			t.Errorf("cap=%s image=%q: got %q want %q", c.cap, c.image, got, c.want)
		}
	}
	if _, err := resolveFile(t, gwBase+"registryCache: {enabled: true, storage: {image: /srv/runbox/registry-cache/x.img}}\n", nil, nil); err == nil {
		t.Error("image inside the cache dir accepted")
	}
	if _, err := resolveFile(t, gwBase+"registryCache: {enabled: true, storage: {image: none}}\n", nil, nil); err != nil {
		t.Errorf("image: none rejected: %v", err)
	}
}

func TestParseDurationDays(t *testing.T) {
	ok := map[string]time.Duration{"7d": 168 * time.Hour, "1d12h": 36 * time.Hour, "1.5d": 36 * time.Hour, "36h": 36 * time.Hour, "90m": 90 * time.Minute}
	for in, want := range ok {
		if got, err := ParseDuration(in); err != nil || got != want {
			t.Errorf("%s -> %v %v, want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "d", "7", "7dd", "h", "-1d", "xd"} {
		if _, err := ParseDuration(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestCacheRulesConfig(t *testing.T) {
	r, err := resolveFile(t, gwBase+`registryCache:
  enabled: true
  eviction: {maxAge: 30d}
  rules:
    - match: '^docker\.io/.+'
      eviction: {maxAge: 7d}
      staleOnError: true
    - match: '^docker\.io/library/busybox$'
      eviction: {pin: true}
    - {match: '^ghcr\.io/', staleOnError: false, staleMaxAge: 2d, upstreamTimeout: 10s, cache: false}
runner: {registries: [docker.io, ghcr.io]}
`, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rs := r.RegistryCache.Rules
	if len(rs) != 3 || rs[0].Eviction.MaxAge.Duration != 168*time.Hour || !*rs[0].StaleOnError || !rs[1].Eviction.Pin ||
		*rs[2].Cache || rs[2].UpstreamTimeout.Duration != 10*time.Second || r.RegistryCache.Eviction.MaxAge.Duration != 720*time.Hour {
		t.Fatalf("rules: %+v", rs)
	}
	bad := map[string]string{
		"no match":          `[{eviction: {maxAge: 1d}}]`,
		"bad regexp":        `[{match: '(', eviction: {maxAge: 1d}}]`,
		"pin and maxAge":    `[{match: x, eviction: {pin: true, maxAge: 1d}}]`,
		"pin without cache": `[{match: x, eviction: {pin: true}, cache: false}]`,
		"empty rule":        `[{match: x}]`,
		"unknown key":       `[{match: x, ttl: 1d}]`,
		"bad duration":      `[{match: x, eviction: {maxAge: 7days}}]`,
		"timeout too low":   `[{match: x, upstreamTimeout: 1ms}]`,
	}
	for name, rules := range bad {
		if _, err := resolveFile(t, gwBase+"registryCache: {enabled: true, rules: "+rules+"}\n", nil, nil); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// Rules given as JSON (CLI/env) round-trip through -print-config's rendering.
func TestRulesJSONRoundTrip(t *testing.T) {
	o, _ := optionByKey("registryCache.rules")
	c := Default()
	in := `[{"match":"^ghcr\\.io/x-pr-","eviction":{"maxAge":"1d"},"staleMaxAge":"1d"},{"match":"^docker\\.io/library/postgres$","eviction":{"pin":true}},{"match":"y","cache":false,"upstreamTimeout":"10s","staleOnError":false}]`
	if err := o.set(c, in); err != nil {
		t.Fatal(err)
	}
	out := o.get(c)
	for _, want := range []string{`"match":"^ghcr\\.io/x-pr-"`, `"eviction":{"maxAge":"24h0m0s"}`, `"eviction":{"pin":true}`, `"cache":false`, `"staleOnError":false`} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered rules lack %s:\n%s", want, out)
		}
	}
	if strings.Contains(out, "null") || strings.Contains(out, `"Match"`) {
		t.Errorf("rendered rules not tidy: %s", out)
	}
	c2 := Default()
	if err := o.set(c2, out); err != nil || len(c2.RegistryCache.Rules) != 3 || !c2.RegistryCache.Rules[1].Eviction.Pin {
		t.Fatalf("round trip: %v %+v", err, c2.RegistryCache.Rules)
	}
}
