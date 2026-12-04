package http

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"
	"time"

	"github.com/reugn/auth-server/internal/config"
	"gopkg.in/yaml.v3"
)

// DefaultWhitelistReloadInterval is the default polling interval used by
// the white-list reloader when none is configured.
const DefaultWhitelistReloadInterval = 10 * time.Second

// WhiteListManager owns the active IPWhiteList and supports replacing it
// atomically at runtime by re-reading the service configuration file.
//
// The active list is stored in an atomic pointer: request goroutines load
// an immutable snapshot and never observe a partially updated list. A
// failed reload leaves the previous snapshot in place.
type WhiteListManager struct {
	current atomic.Pointer[IPWhiteList]
}

// NewWhiteListManager returns a WhiteListManager initialised with wl.
func NewWhiteListManager(wl *IPWhiteList) *WhiteListManager {
	manager := &WhiteListManager{}
	manager.current.Store(wl)
	return manager
}

// Current returns the active white-list snapshot. The returned value must
// not be mutated; it is safe for concurrent use while reloads happen.
func (m *WhiteListManager) Current() *IPWhiteList {
	return m.current.Load()
}

// Allowed reports whether ip is permitted by the active white list.
func (m *WhiteListManager) Allowed(ip string) bool {
	return m.Current().isAllowed(ip)
}

// ReloadFromFile reads the service configuration at path, parses and
// validates it, builds the white list and atomically switches the active
// snapshot.
//
// If reading, parsing, validation or white-list construction fails, the
// previous white list remains active and the error is returned (and logged
// by the caller). On success the new list is immediately visible to all
// subsequent calls to Current/Allowed.
func (m *WhiteListManager) ReloadFromFile(path string) (*IPWhiteList, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read configuration file %s: %w", path, err)
	}

	// Parse into a config with defaults so that omitted sections keep their
	// default values, matching the startup path in cmd/auth.
	cfg := config.NewServiceDefault()
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse configuration file %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration in %s: %w", path, err)
	}

	wl, err := NewIPWhiteList(cfg.HTTP.Rate.WhiteList)
	if err != nil {
		return nil, fmt.Errorf("build white list from %s: %w", path, err)
	}

	// Atomic switch: all future loads observe the new list; goroutines that
	// already loaded the old snapshot keep using it until their request ends.
	m.current.Store(wl)

	slog.Info("White list reloaded from configuration",
		"path", path,
		"whiteListEntries", len(cfg.HTTP.Rate.WhiteList),
		"allowAny", wl.allowAny)

	return wl, nil
}

// RunReloader polls path at interval and reloads the white list. Reload
// failures are logged and the loop continues with the previous list still
// serving. The loop exits when ctx is canceled; an in-progress reload runs
// to completion first.
func (m *WhiteListManager) RunReloader(ctx context.Context, path string, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultWhitelistReloadInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			slog.Debug("White list reloader stopped")
			return
		case <-ticker.C:
			if _, err := m.ReloadFromFile(path); err != nil {
				slog.Error("White list reload failed; keeping the previous white list",
					"path", path, "error", err)
			}
		}
	}
}
