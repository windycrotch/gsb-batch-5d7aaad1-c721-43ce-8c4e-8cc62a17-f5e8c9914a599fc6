package configuration

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"sync"
)

// ManagedSource is a Source whose own settings (url, ref, path, …) live in
// the config tree it feeds, under Key, so a fetched document can update
// them (rfc CFG-001 §6). Before each fetch it reads the effective settings:
//
//   - a changed "url" must be allowed by Origins, else the old settings
//     stay (ErrOrigin, logged);
//   - any change is tried first (a trial fetch with the new settings); only
//     if it succeeds do the new settings take over, else the old stay;
//   - the secret and the origins are never read from the tree: Secret is
//     fixed at construction (from a file or env by the consumer).
//
// Settings not in the tree fall back to Bootstrap.
type ManagedSource struct {
	Type      string         // registered source type ("git")
	Key       string         // tree key of the settings, e.g. "config.src"
	Bootstrap map[string]any // CLI/env settings
	Secret    any            // passed to the factory as settings["secret"]; never from the tree
	Origins   Origins
	Log       *slog.Logger

	mu      sync.Mutex
	cfg     Configuration // the tree to read settings from (SetConfig)
	applied map[string]any
	src     Source
}

// secretKeys are never taken from a fetched document.
var secretKeys = []string{"secret", "secretFile", "origins"}

// SetConfig points the source at the configuration it feeds.
func (m *ManagedSource) SetConfig(c Configuration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg = c
}

func (m *ManagedSource) Name() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.src != nil {
		return m.src.Name()
	}
	return m.Type
}

// Fetch fetches with the current settings, switching to changed ones only
// after they work.
func (m *ManagedSource) Fetch(ctx context.Context) ([]byte, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	want := m.wanted()
	if m.src == nil {
		src, err := m.build(want)
		if err != nil {
			return nil, "", err
		}
		m.src, m.applied = src, want
		return src.Fetch(ctx)
	}
	if !reflect.DeepEqual(want, m.applied) {
		if doc, ver, ok := m.tryNew(ctx, want); ok {
			return doc, ver, nil
		}
	}
	return m.src.Fetch(ctx)
}

// tryNew switches to want if it is allowed and a fetch with it succeeds.
func (m *ManagedSource) tryNew(ctx context.Context, want map[string]any) ([]byte, string, bool) {
	log := m.logger()
	src, err := m.build(want)
	if err == nil {
		var doc []byte
		var ver string
		if doc, ver, err = src.Fetch(ctx); err == nil {
			log.Info("configuration source settings changed", "source", src.Name())
			m.src, m.applied = src, want
			return doc, ver, true
		}
	}
	log.Error("configuration source settings change rejected; keeping the current ones", "err", err)
	return nil, "", false
}

// wanted: the effective settings (tree over Bootstrap), without secrets.
func (m *ManagedSource) wanted() map[string]any {
	out := clone(m.Bootstrap)
	if m.cfg != nil {
		if v, ok := m.cfg.Value(m.Key); ok {
			if tm, ok := v.(map[string]any); ok {
				out = merge(out, tm)
			}
		}
	}
	for _, k := range secretKeys {
		delete(out, k)
		if bv, ok := m.Bootstrap[k]; ok && k != "secret" {
			out[k] = bv
		}
	}
	return out
}

func (m *ManagedSource) build(settings map[string]any) (Source, error) {
	u, _ := settings["url"].(string)
	if u != "" && !m.Origins.Allows(u) {
		return nil, fmt.Errorf("%w: %s", ErrOrigin, redact(u))
	}
	s := clone(settings)
	if m.Secret != nil {
		s["secret"] = m.Secret
	}
	return NewSource(m.Type, s)
}

func (m *ManagedSource) logger() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.New(slog.DiscardHandler)
}
