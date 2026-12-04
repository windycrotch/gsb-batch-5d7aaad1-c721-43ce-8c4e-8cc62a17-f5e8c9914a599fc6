// Package configuration is a layered, reloadable configuration read by key
// at the point of use (rfc CFG-001).
//
// Values live in a tree addressed by dotted keys ("profiles.a.maxRunners").
// The effective value of a key comes from layers, highest wins:
//
//	defaults < sources (in order) < env < flags < runtime overrides (Set)
//
// A source's document is a patch: present keys set, null removes, absent
// keys keep their previous value. Readers always see one immutable
// snapshot; a reload swaps it atomically and then notifies OnChange
// handlers whose patterns match a changed key.
package configuration

import (
	"context"
	"fmt"
)

// Configuration is read by key wherever a configurable value is needed, so
// the caller always gets the latest one. Implementations: Reloadable (the
// real one) and Static (fixed, for tests and simple uses). It is composed
// of small interfaces so a component can depend on just the part it uses
// (e.g. Reader).
type Configuration interface {
	Reader
	Writer
	Observable
	// Load fetches every source, merges the layers, swaps the effective
	// tree and notifies OnChange handlers.
	Load(ctx context.Context) error
}

// Reader reads the effective configuration.
type Reader interface {
	// Get returns the value at key as text ("" when absent; lists and maps
	// as YAML flow). Typed reads: the package functions Get and GetOr.
	Get(key string) string
	// Value returns the raw value at key (leaf or subtree).
	Value(key string) (any, bool)
	Has(key string) bool
	// Keys lists the effective leaf keys matching pattern, sorted.
	Keys(pattern string) []string
}

// Writer changes runtime overrides.
type Writer interface {
	// Set puts a runtime override on top of every layer; it survives
	// reloads until a source changes its own value for key. Returns the
	// previous effective value.
	Set(key string, v any) (old any, err error)
	// Remove drops the runtime override for key (the layers below show
	// again). Returns the previous effective value.
	Remove(key string) (old any, err error)
}

// Observable: change notification and views.
type Observable interface {
	// OnChange calls fn after every change of an effective key matching one
	// of patterns ("*" one segment, "**" any depth, AnyKey everything; a
	// pattern also matches keys below what it names).
	OnChange(patterns []string, fn func(Change)) (unsubscribe func())
	// Sub is a view of the subtree at prefix: keys are relative to it.
	Sub(prefix string) Configuration
	// Snapshot is a frozen view, for reading several keys consistently.
	Snapshot() Configuration
}

// Change describes one applied change set.
type Change struct {
	Keys     []string      // changed effective keys (added, removed, modified), sorted
	Old, New Configuration // frozen snapshots before and after
}

// Get returns the value at key converted to T: an error if absent or not
// convertible.
func Get[T any](c Reader, key string) (T, error) {
	v, ok := c.Value(key)
	if !ok {
		var zero T
		return zero, fmt.Errorf("configuration: %s is not set", key)
	}
	t, err := convert[T](v)
	if err != nil {
		return t, fmt.Errorf("configuration: %s: %w", key, err)
	}
	return t, nil
}

// GetOr returns the value at key converted to T, or def if it is absent or
// not convertible.
func GetOr[T any](c Reader, key string, def T) T {
	t, err := Get[T](c, key)
	if err != nil {
		return def
	}
	return t
}
