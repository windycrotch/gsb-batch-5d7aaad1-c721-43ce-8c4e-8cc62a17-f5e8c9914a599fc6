package configuration

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// ErrReadOnly: Set/Remove/Load on a frozen view.
var ErrReadOnly = errors.New("configuration: read-only view")

// frozen is an immutable tree: snapshots, Sub views of snapshots, and the
// leaves of every implementation. Never modified after creation.
type frozen struct {
	tree map[string]any
}

func (f *frozen) Value(key string) (any, bool) { return lookup(f.tree, key) }

func (f *frozen) Has(key string) bool {
	_, ok := f.Value(key)
	return ok
}

func (f *frozen) Get(key string) string {
	v, ok := f.Value(key)
	if !ok {
		return ""
	}
	return text(v)
}

// text renders a value: scalars plainly, lists and maps as YAML flow.
func text(v any) string {
	if isScalar(v) {
		return fmt.Sprint(v)
	}
	n := &yaml.Node{}
	if err := n.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	setFlow(n)
	b, err := yaml.Marshal(n)
	if err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimSpace(string(b))
}

func setFlow(n *yaml.Node) {
	n.Style |= yaml.FlowStyle
	for _, c := range n.Content {
		setFlow(c)
	}
}

func (f *frozen) Keys(pattern string) []string {
	var out []string
	for k := range flatten(f.tree) {
		if match(pattern, k) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func (f *frozen) Snapshot() Configuration { return f }

func (f *frozen) Sub(prefix string) Configuration {
	v, ok := lookup(f.tree, prefix)
	m, isMap := v.(map[string]any)
	if !ok || !isMap {
		return &frozen{tree: map[string]any{}}
	}
	return &frozen{tree: m}
}

func (f *frozen) Load(context.Context) error             { return ErrReadOnly }
func (f *frozen) Set(string, any) (any, error)           { return nil, ErrReadOnly }
func (f *frozen) Remove(string) (any, error)             { return nil, ErrReadOnly }
func (f *frozen) OnChange([]string, func(Change)) func() { return func() {} }

// changedKeys lists the effective leaf keys that differ between a and b
// (added, removed, modified), sorted.
func changedKeys(a, b map[string]any) []string {
	fa, fb := flatten(a), flatten(b)
	var out []string
	for k, va := range fa {
		if vb, ok := fb[k]; !ok || !sameValue(va, vb) {
			out = append(out, k)
		}
	}
	for k := range fb {
		if _, ok := fa[k]; !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func sameValue(a, b any) bool {
	return text(a) == text(b) && fmt.Sprintf("%T", a) == fmt.Sprintf("%T", b)
}

// Diff lists per-key changes from old to new as "key: old -> new" (or
// "+key: new", "-key: old"), sorted. mask(key) true prints *** for both
// values (secrets).
func Diff(old, cur Reader, mask func(key string) bool) []string {
	var out []string
	keys := map[string]bool{}
	for _, k := range old.Keys(AnyKey) {
		keys[k] = true
	}
	for _, k := range cur.Keys(AnyKey) {
		keys[k] = true
	}
	for k := range keys {
		ov, oOK := old.Value(k)
		nv, nOK := cur.Value(k)
		if oOK && nOK && sameValue(ov, nv) {
			continue
		}
		o, n := text(ov), text(nv)
		if mask != nil && mask(k) {
			o, n = "***", "***"
		}
		switch {
		case !oOK:
			out = append(out, "+"+k+": "+n)
		case !nOK:
			out = append(out, "-"+k+": "+o)
		default:
			out = append(out, k+": "+o+" -> "+n)
		}
	}
	sort.Strings(out)
	return out
}
