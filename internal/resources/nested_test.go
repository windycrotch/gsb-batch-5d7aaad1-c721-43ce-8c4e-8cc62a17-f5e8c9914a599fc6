package resources

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeNested(t *testing.T, dir, id string, c map[string]any) {
	t.Helper()
	d := filepath.Join(dir, "containers", id)
	_ = os.MkdirAll(d, 0o755)
	b, _ := json.Marshal(c)
	if err := os.WriteFile(filepath.Join(d, "config.v2.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func hexID(c byte) string { return strings.Repeat(string(c), 64) }

// Fixtures shaped like real containers on bbb-invoices (actions/runner
// 2.338.1, 2026-11-10): names are "<32 hex>_<image>_<6 hex>" for job,
// service and action alike; only services carry a network alias.
func TestListNestedClassifies(t *testing.T) {
	d := t.TempDir()
	lbl := map[string]string{"3f9a1c": ""}
	writeNested(t, d, hexID('a'), map[string]any{"Name": "/3531f264027b4fce87c495f64e5753a0_node22bookwormslim_a1b2c3",
		"Config": map[string]any{"Image": "node:22-bookworm-slim", "Labels": lbl, "Entrypoint": []string{"tail"}, "Cmd": []string{"-f", "/dev/null"}},
		"State":  map[string]any{"Running": true}})
	writeNested(t, d, hexID('b'), map[string]any{"Name": "/63ceaa62272b4c4ca3c3e825ac925f3c_postgres16_d4e5f6",
		"Config":          map[string]any{"Image": "docker.io/library/postgres:16", "Labels": lbl, "Entrypoint": []string{"docker-entrypoint.sh"}},
		"State":           map[string]any{"Running": true},
		"NetworkSettings": map[string]any{"Networks": map[string]any{"github_network_x": map[string]any{"Aliases": []string{"db"}}}}})
	writeNested(t, d, hexID('c'), map[string]any{"Name": "/527dbf6d34834b57aa6395c902b96a79_alpine320_9c1d2e",
		"Config": map[string]any{"Image": "alpine:3.20", "Labels": lbl}, "State": map[string]any{"Running": false}})
	writeNested(t, d, hexID('d'), map[string]any{"Name": "/silly_turing",
		"Config": map[string]any{"Image": "ghcr.io/o/tool@sha256:0123456789abcdef0123456789abcdef", "Labels": map[string]string{"com.docker.compose.project": "x"}},
		"State":  map[string]any{"Running": true}})
	_ = os.MkdirAll(filepath.Join(d, "containers", "short"), 0o755) // ignored
	ns, err := ListNested(d)
	if err != nil || len(ns) != 4 {
		t.Fatalf("%v %d", err, len(ns))
	}
	got := map[string]Nested{}
	for _, n := range ns {
		got[n.ID[:1]] = n
	}
	if n := got["a"]; n.Role != RoleJob || n.Image != "node:22-bookworm-slim" {
		t.Errorf("job container: %+v", n)
	}
	if n := got["b"]; n.Role != RoleService || n.Service != "db" || n.Image != "postgres:16" {
		t.Errorf("service: %+v", n)
	}
	if n := got["c"]; n.Role != RoleAction || n.Running {
		t.Errorf("action: %+v", n)
	}
	if n := got["d"]; n.Role != RoleStep || n.Image != "ghcr.io/o/tool@sha256:0123456789ab" {
		t.Errorf("step: %+v", n)
	}
	if ns, err := ListNested(filepath.Join(d, "nope")); err != nil || ns != nil {
		t.Fatal("missing docker dir must be empty, no error")
	}
}

// compose sets the container name as an alias too ("c-a-1" -> [c-a-1, a]):
// that is a step container, not a service.
func TestComposeAliasIsNotService(t *testing.T) {
	d := t.TempDir()
	writeNested(t, d, hexID('e'), map[string]any{"Name": "/c-a-1",
		"Config":          map[string]any{"Image": "alpine:3.20", "Labels": map[string]string{"com.docker.compose.project": "c"}},
		"NetworkSettings": map[string]any{"Networks": map[string]any{"c_default": map[string]any{"Aliases": []string{"c-a-1", "a"}}}}})
	ns, _ := ListNested(d)
	if len(ns) != 1 || ns[0].Role != RoleStep {
		t.Fatalf("compose container: %+v", ns)
	}
}
