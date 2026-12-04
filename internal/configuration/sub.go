package configuration

import (
	"context"
	"strings"
)

// sub is a live view of parent's subtree at prefix: reads see the parent's
// latest tree; Set/Remove/OnChange take keys relative to prefix.
type sub struct {
	parent Configuration
	prefix string
}

func (s *sub) abs(key string) string { return join(s.prefix, key) }

func (s *sub) Load(ctx context.Context) error     { return s.parent.Load(ctx) }
func (s *sub) Get(key string) string              { return s.parent.Get(s.abs(key)) }
func (s *sub) Value(key string) (any, bool)       { return s.parent.Value(s.abs(key)) }
func (s *sub) Has(key string) bool                { return s.parent.Has(s.abs(key)) }
func (s *sub) Snapshot() Configuration            { return s.parent.Snapshot().Sub(s.prefix) }
func (s *sub) Sub(prefix string) Configuration    { return &sub{parent: s.parent, prefix: s.abs(prefix)} }
func (s *sub) Set(key string, v any) (any, error) { return s.parent.Set(s.abs(key), v) }
func (s *sub) Remove(key string) (any, error)     { return s.parent.Remove(s.abs(key)) }

func (s *sub) Keys(pattern string) []string {
	var out []string
	for _, k := range s.parent.Keys(s.abs(pattern)) {
		out = append(out, strings.TrimPrefix(k, s.prefix+"."))
	}
	return out
}

// OnChange registers prefixed patterns; the Change it delivers has keys and
// snapshots relative to prefix.
func (s *sub) OnChange(patterns []string, fn func(Change)) func() {
	abs := make([]string, len(patterns))
	for i, p := range patterns {
		abs[i] = s.abs(p)
	}
	return s.parent.OnChange(abs, func(c Change) {
		keys := make([]string, len(c.Keys))
		for i, k := range c.Keys {
			keys[i] = strings.TrimPrefix(k, s.prefix+".")
		}
		fn(Change{Keys: keys, Old: c.Old.Sub(s.prefix), New: c.New.Sub(s.prefix)})
	})
}
