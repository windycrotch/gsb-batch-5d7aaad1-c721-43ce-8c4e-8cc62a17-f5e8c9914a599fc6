package config

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// DefaultWhitelistReloadInterval is the default polling interval for the
	// configuration file that backs the IP white list.
	DefaultWhitelistReloadInterval = 10 * time.Second
	// DefaultRateBucketIdleTTL is the default idle period after which a
	// per-IP rate-limit bucket is reclaimed.
	DefaultRateBucketIdleTTL = 5 * time.Minute
	// DefaultRateBucketSweepInterval is the default interval between idle
	// bucket sweeps.
	DefaultRateBucketSweepInterval = 30 * time.Second
	// DefaultShutdownDrainTimeout is the default maximum time the server
	// waits for in-flight requests during graceful shutdown.
	DefaultShutdownDrainTimeout = 15 * time.Second
)

// Duration is a time.Duration that can be configured from YAML.
//
// A duration may be expressed as a Go duration string (e.g. "250ms", "30s",
// "5m") or as a non-negative integer, which is interpreted as seconds.
type Duration time.Duration

// Std returns the value as a standard library time.Duration.
func (d Duration) Std() time.Duration {
	return time.Duration(d)
}

// String renders the duration as a Go duration string.
func (d Duration) String() string {
	return time.Duration(d).String()
}

// MarshalJSON renders the duration as a JSON string.
func (d Duration) MarshalJSON() ([]byte, error) {
	return []byte(`"` + time.Duration(d).String() + `"`), nil
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf(
			"invalid duration at line %d: expected a duration string such as %q or a number of seconds",
			value.Line, `"30s"`)
	}

	raw := strings.TrimSpace(value.Value)

	// Prefer Go duration syntax ("250ms", "30s", "5m").
	if parsed, err := time.ParseDuration(raw); err == nil {
		if parsed < 0 {
			return fmt.Errorf("duration must be non-negative: %s", raw)
		}
		*d = Duration(parsed)
		return nil
	}

	// A bare integer is interpreted as seconds.
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if seconds < 0 {
			return fmt.Errorf("duration must be non-negative: %d seconds", seconds)
		}
		*d = Duration(time.Duration(seconds) * time.Second)
		return nil
	}

	return fmt.Errorf(
		"invalid duration %q at line %d: expected a Go duration string such as %q or a number of seconds",
		value.Value, value.Line, `"30s"`)
}

// MarshalYAML implements yaml.Marshaler and renders the duration as a string.
func (d Duration) MarshalYAML() (any, error) {
	return time.Duration(d).String(), nil
}

// Runtime contains operational tuning for the HTTP service: background
// maintenance intervals and graceful shutdown behaviour.
type Runtime struct {
	// ConfigPath is the configuration file watched for white-list reloads.
	// When the service is started with the --config flag, that path is used
	// instead of this value.
	ConfigPath string `yaml:"config-path" json:"config-path"`
	// WhitelistReloadInterval is the polling interval for configuration file
	// changes that trigger a white-list reload.
	WhitelistReloadInterval Duration `yaml:"whitelist-reload-interval" json:"whitelist-reload-interval"`
	// RateBucketIdleTTL is the time a per-IP token bucket may remain idle
	// before the idle-reclamation sweep removes it.
	RateBucketIdleTTL Duration `yaml:"rate-bucket-idle-ttl" json:"rate-bucket-idle-ttl"`
	// RateBucketSweepInterval is the interval between idle-bucket sweeps.
	RateBucketSweepInterval Duration `yaml:"rate-bucket-sweep-interval" json:"rate-bucket-sweep-interval"`
	// ShutdownDrainTimeout is the finite window granted to in-flight requests
	// while stopping the service. Connections still active after the window
	// are closed.
	ShutdownDrainTimeout Duration `yaml:"shutdown-drain-timeout" json:"shutdown-drain-timeout"`
}

// NewRuntimeDefault returns a Runtime configuration with default values.
func NewRuntimeDefault() *Runtime {
	return &Runtime{
		ConfigPath:              "config/service_config.yml",
		WhitelistReloadInterval: Duration(DefaultWhitelistReloadInterval),
		RateBucketIdleTTL:       Duration(DefaultRateBucketIdleTTL),
		RateBucketSweepInterval: Duration(DefaultRateBucketSweepInterval),
		ShutdownDrainTimeout:    Duration(DefaultShutdownDrainTimeout),
	}
}

// validate validates the Runtime configuration properties.
func (r *Runtime) validate() error {
	if r == nil {
		return errors.New("runtime config is nil")
	}
	if time.Duration(r.WhitelistReloadInterval) <= 0 {
		return errors.New("invalid whitelist-reload-interval: must be greater than zero")
	}
	if time.Duration(r.RateBucketIdleTTL) <= 0 {
		return errors.New("invalid rate-bucket-idle-ttl: must be greater than zero")
	}
	if time.Duration(r.RateBucketSweepInterval) <= 0 {
		return errors.New("invalid rate-bucket-sweep-interval: must be greater than zero")
	}
	if time.Duration(r.ShutdownDrainTimeout) <= 0 {
		return errors.New("invalid shutdown-drain-timeout: must be greater than zero")
	}
	return nil
}
