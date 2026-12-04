package configuration

import (
	"context"
	"sync"
)

// Static is a fixed configuration, for tests and simple uses: built from a
// tree or a YAML document, changed only by Set/Remove (which notify
// OnChange handlers like a reload would). Load is a no-op.
type Static struct {
	mu       sync.Mutex
	cur      *frozen
	handlers handlers
}

// NewStatic returns a Static holding a copy of tree (nil = empty). Keys
// with dots in tree's map keys are not split: pass nested maps.
func NewStatic(tree map[string]any) *Static {
	if tree == nil {
		tree = map[string]any{}
	}
	return &Static{cur: &frozen{tree: patch(map[string]any{}, normalize(tree).(map[string]any))}}
}

// NewStaticYAML returns a Static from a YAML mapping.
func NewStaticYAML(doc string) (*Static, error) {
	m, err := parseDoc([]byte(doc))
	if err != nil {
		return nil, err
	}
	return &Static{cur: &frozen{tree: patch(map[string]any{}, m)}}, nil
}

func (s *Static) snap() *frozen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

func (s *Static) Load(context.Context) error                  { return nil }
func (s *Static) Get(key string) string                       { return s.snap().Get(key) }
func (s *Static) Value(key string) (any, bool)                { return s.snap().Value(key) }
func (s *Static) Has(key string) bool                         { return s.snap().Has(key) }
func (s *Static) Keys(pattern string) []string                { return s.snap().Keys(pattern) }
func (s *Static) Snapshot() Configuration                     { return s.snap() }
func (s *Static) Sub(prefix string) Configuration             { return &sub{parent: s, prefix: prefix} }
func (s *Static) OnChange(p []string, fn func(Change)) func() { return s.handlers.add(p, fn) }

// Replace swaps the whole tree (a copy of tree) and notifies handlers of
// every changed key: the way to publish a derived configuration (e.g. one
// computed from another) in one step.
func (s *Static) Replace(tree map[string]any) {
	if tree == nil {
		tree = map[string]any{}
	}
	next := &frozen{tree: patch(map[string]any{}, normalize(tree).(map[string]any))}
	s.mu.Lock()
	old := s.cur
	s.cur = next
	s.mu.Unlock()
	s.handlers.notify(old, next)
}

// Set replaces the value at key and notifies.
func (s *Static) Set(key string, v any) (any, error) {
	return s.update(key, func(t map[string]any) { setPath(t, key, normalize(v)) })
}

// Remove deletes key and notifies.
func (s *Static) Remove(key string) (any, error) {
	return s.update(key, func(t map[string]any) { deletePath(t, key) })
}

func (s *Static) update(key string, edit func(map[string]any)) (any, error) {
	s.mu.Lock()
	old := s.cur
	t := clone(old.tree)
	edit(t)
	s.cur = &frozen{tree: t}
	next := s.cur
	s.mu.Unlock()
	prev, _ := old.Value(key)
	s.handlers.notify(old, next)
	return prev, nil
}

var _ Configuration = (*Static)(nil)
