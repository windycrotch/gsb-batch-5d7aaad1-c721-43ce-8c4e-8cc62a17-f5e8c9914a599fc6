package runtime

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// renderRegistries runs the runner image's runbox-registries render against
// temp dirs (as the entrypoint does at container start), with an existing
// Docker config (nil = none). Returns the runner's Docker config afterwards
// ("" = not written) and the home dir.
func renderRegistries(t *testing.T, existing map[string]any) (map[string]any, string) {
	t.Helper()
	for _, bin := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	cfg := filepath.Join(home, ".docker", "config.json")
	if existing != nil {
		_ = os.MkdirAll(filepath.Dir(cfg), 0o700)
		b, _ := json.Marshal(existing)
		if err := os.WriteFile(cfg, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// the 0.2x env names: a 1.x image under a 0.2x daemon (rfc RBX-001)
	cmd := exec.Command("bash", "../../image/runbox-registries.sh", "render")
	cmd.Env = append(os.Environ(), "GHA_REGISTRIES_TEST=1",
		"GHA_CERTS_DIR="+filepath.Join(root, "certs"), "GHA_STATE_DIR="+filepath.Join(root, "state"),
		"GHA_RUNNER_HOME="+home, "GHA_RUNNER_USER=runner",
		"GHA_REGISTRY_CACHE_URL=http://10.213.0.1:5500", "GHA_REGISTRY_CACHE_TOKEN=tokTOKENtokTOKEN1234",
		"GHA_REGISTRY_CACHE_REGISTRIES=docker.io,ghcr.io")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("render: %v\n%s", err, out)
	}
	for _, r := range []string{"docker.io", "ghcr.io"} {
		h, err := os.ReadFile(filepath.Join(root, "certs", r, "hosts.toml"))
		if err != nil || !strings.Contains(string(h), "/v2/r/tokTOKENtokTOKEN1234/"+r) {
			t.Fatalf("%s mirror not rendered: %v %s", r, err, h)
		}
	}
	env, err := os.ReadFile(filepath.Join(home, ".config", "gha", "registry-cache.env"))
	if err != nil || !strings.Contains(string(env), "RUNBOX_REGISTRY_CACHE_TOKEN=tokTOKENtokTOKEN1234") {
		t.Fatalf("relay config: %v %s", err, env)
	}
	if st, _ := os.Stat(filepath.Join(home, ".config", "gha", "registry-cache.env")); st.Mode().Perm() != 0o600 {
		t.Fatalf("relay config mode %v (it holds the runner's token)", st.Mode().Perm())
	}
	b, err := os.ReadFile(cfg)
	if os.IsNotExist(err) {
		return nil, home
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("config.json: %v %s", err, b)
	}
	return got, home
}

// rfc GHA-021: the runner's Docker config never names a credential helper
// (containers mounting it would fail every pull); a gha one left by an
// older image is removed, everything else in the file is kept.
func TestRenderLeavesDockerConfigPlain(t *testing.T) {
	if got, _ := renderRegistries(t, nil); got != nil {
		t.Fatalf("no config before: none written, got %v", got)
	}
	got, _ := renderRegistries(t, map[string]any{"credsStore": "gha", "auths": map[string]any{"ghcr.io": map[string]any{"auth": "dTpw"}}})
	if _, ok := got["credsStore"]; ok {
		t.Fatalf("leftover credsStore gha kept: %v", got)
	}
	if got["auths"] == nil {
		t.Fatal("existing logins must be kept")
	}
	got, _ = renderRegistries(t, map[string]any{"credsStore": "desktop", "proxies": map[string]any{}})
	if got["credsStore"] != "desktop" || got["proxies"] == nil {
		t.Fatalf("a job's own settings must be left alone: %v", got)
	}
}
