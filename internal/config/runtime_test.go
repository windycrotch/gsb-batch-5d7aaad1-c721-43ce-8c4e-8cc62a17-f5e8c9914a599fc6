package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestDurationUnmarshalYAML(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		want    time.Duration
		wantErr bool
	}{
		{"go duration string", `"30s"`, 30 * time.Second, false},
		{"milliseconds string", `"250ms"`, 250 * time.Millisecond, false},
		{"minutes string", `"5m"`, 5 * time.Minute, false},
		{"plain integer is seconds", `12`, 12 * time.Second, false},
		{"zero", `0`, 0, false},
		{"invalid string", `"not-a-duration"`, 0, true},
		{"negative string", `"-1s"`, 0, true},
		{"negative integer", `-3`, 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var doc struct {
				D Duration `yaml:"d"`
			}
			payload := []byte("d: " + tt.yaml + "\n")
			err := yaml.Unmarshal(payload, &doc)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error parsing %q, got d=%s", tt.yaml, doc.D.Std())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := doc.D.Std(); got != tt.want {
				t.Fatalf("got %s, want %s", got, tt.want)
			}
		})
	}

	// A non-scalar node cannot be decoded as a duration.
	var bad struct {
		D Duration `yaml:"d"`
	}
	if err := yaml.Unmarshal([]byte("d: {a: b}\n"), &bad); err == nil {
		t.Fatal("expected error for mapping duration")
	}
}

func TestRuntimeDefaultAndValidate(t *testing.T) {
	r := NewRuntimeDefault()
	if err := r.validate(); err != nil {
		t.Fatalf("default runtime must be valid: %v", err)
	}
	if r.WhitelistReloadInterval.Std() != DefaultWhitelistReloadInterval {
		t.Fatal("unexpected default reload interval")
	}
	if r.RateBucketIdleTTL.Std() != DefaultRateBucketIdleTTL {
		t.Fatal("unexpected default idle TTL")
	}
	if r.RateBucketSweepInterval.Std() != DefaultRateBucketSweepInterval {
		t.Fatal("unexpected default sweep interval")
	}
	if r.ShutdownDrainTimeout.Std() != DefaultShutdownDrainTimeout {
		t.Fatal("unexpected default drain timeout")
	}

	bad := *r
	bad.RateBucketIdleTTL = Duration(0)
	if err := bad.validate(); err == nil {
		t.Fatal("expected validation error for zero idle TTL")
	}

	var nilRuntime *Runtime
	if err := nilRuntime.validate(); err == nil {
		t.Fatal("expected error for nil runtime")
	}
}

// loadSampleConfig decodes and validates a repository config sample using
// the same defaults path as cmd/auth.readConfiguration.
func loadSampleConfig(t *testing.T, relPath string) *Service {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", relPath))
	if err != nil {
		t.Fatalf("read sample %s: %v", relPath, err)
	}
	cfg := NewServiceDefault()
	if err := yaml.Unmarshal(data, cfg); err != nil {
		t.Fatalf("unmarshal %s: %v", relPath, err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("invalid sample %s: %v", relPath, err)
	}
	return cfg
}

func TestSampleServiceConfig(t *testing.T) {
	cfg := loadSampleConfig(t, filepath.Join("config", "service_config.yml"))
	if cfg.Runtime == nil {
		t.Fatal("runtime section not decoded")
	}
	if got := cfg.Runtime.WhitelistReloadInterval.Std(); got != 10*time.Second {
		t.Errorf("reload interval = %s, want 10s", got)
	}
	if got := cfg.Runtime.RateBucketIdleTTL.Std(); got != 5*time.Minute {
		t.Errorf("idle TTL = %s, want 5m", got)
	}
	if got := cfg.Runtime.RateBucketSweepInterval.Std(); got != 30*time.Second {
		t.Errorf("sweep interval = %s, want 30s", got)
	}
	if got := cfg.Runtime.ShutdownDrainTimeout.Std(); got != 15*time.Second {
		t.Errorf("drain timeout = %s, want 15s", got)
	}
	if len(cfg.HTTP.Rate.WhiteList) != 0 {
		t.Errorf("main sample whitelist should be empty, got %v", cfg.HTTP.Rate.WhiteList)
	}
}

func TestVerifyServiceConfig(t *testing.T) {
	cfg := loadSampleConfig(t, filepath.Join("config", "verify_service_config.yml"))
	if cfg.HTTP.Port != 18081 {
		t.Errorf("verify port = %d, want 18081", cfg.HTTP.Port)
	}
	if cfg.HTTP.Rate.Tps != 1 || cfg.HTTP.Rate.Size != 1 {
		t.Errorf("verify rate = tps %d size %d, want 1/1", cfg.HTTP.Rate.Tps, cfg.HTTP.Rate.Size)
	}
	if got := cfg.Runtime.WhitelistReloadInterval.Std(); got != 500*time.Millisecond {
		t.Errorf("reload interval = %s, want 500ms", got)
	}
	if got := cfg.Runtime.RateBucketIdleTTL.Std(); got != 2*time.Second {
		t.Errorf("idle TTL = %s, want 2s", got)
	}
	if got := cfg.Runtime.RateBucketSweepInterval.Std(); got != time.Second {
		t.Errorf("sweep interval = %s, want 1s", got)
	}
	if got := cfg.Runtime.ShutdownDrainTimeout.Std(); got != 5*time.Second {
		t.Errorf("drain timeout = %s, want 5s", got)
	}
}

func TestRuntimeSectionOverridesDefaults(t *testing.T) {
	// A config without a runtime section keeps the built-in defaults.
	cfg := NewServiceDefault()
	data := []byte("signing-method: RS256\nhttp:\n  port: 9090\n")
	if err := yaml.Unmarshal(data, cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Runtime.RateBucketIdleTTL.Std(); got != DefaultRateBucketIdleTTL {
		t.Fatalf("default idle TTL lost: got %s", got)
	}

	// A partial runtime section overrides only the provided fields.
	data = []byte(`
runtime:
  rate-bucket-idle-ttl: 42s
`)
	cfg = NewServiceDefault()
	if err := yaml.Unmarshal(data, cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Runtime.RateBucketIdleTTL.Std(); got != 42*time.Second {
		t.Errorf("idle TTL = %s, want 42s", got)
	}
	if got := cfg.Runtime.WhitelistReloadInterval.Std(); got != DefaultWhitelistReloadInterval {
		t.Errorf("other runtime default lost: reload = %s", got)
	}
}
