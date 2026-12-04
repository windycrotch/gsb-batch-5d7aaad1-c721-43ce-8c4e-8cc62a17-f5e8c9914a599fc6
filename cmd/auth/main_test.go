package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestReadConfiguration_Samples verifies that the shipped configuration
// samples (including the runtime hot-reload/shutdown tuning) parse and
// validate through the exact startup path used by the CLI.
func TestReadConfiguration_Samples(t *testing.T) {
	samples := []string{
		filepath.Join("..", "..", "config", "service_config.yml"),
		filepath.Join("..", "..", "config", "verify_service_config.yml"),
		filepath.Join("..", "..", "examples", "nginx", "service_config.yml"),
		filepath.Join("..", "..", "examples", "envoy", "service_config.yml"),
		filepath.Join("..", "..", "examples", "traefik", "service_config.yml"),
	}
	for _, path := range samples {
		cfg, err := readConfiguration(path)
		if err != nil {
			t.Fatalf("readConfiguration(%s): %v", path, err)
		}
		if cfg.HTTP == nil || cfg.Runtime == nil {
			t.Fatalf("%s: expected HTTP and Runtime sections", path)
		}
	}
}

// TestReadConfiguration_InvalidYAML verifies startup fails fast on a broken
// configuration file (runtime reloads, by contrast, retain the old list).
func TestReadConfiguration_InvalidYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.yml")
	if err := os.WriteFile(path, []byte("http: [unclosed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readConfiguration(path); err == nil {
		t.Fatal("expected error for invalid YAML configuration")
	}
}
