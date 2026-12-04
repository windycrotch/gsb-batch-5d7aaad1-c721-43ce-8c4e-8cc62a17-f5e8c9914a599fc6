package configuration

import (
	"errors"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// A tree is a parsed document: nested map[string]any whose leaves are YAML
// scalars (string, int, float64, bool), lists ([]any) or explicit nulls (nil,
// only in patches). Keys are dotted paths into it ("a.b.c").

// parseDoc parses a YAML mapping (empty input = empty tree). Anything else
// at the top level is an error.
func parseDoc(b []byte) (map[string]any, error) {
	var v any
	if err := yaml.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	if v == nil {
		return map[string]any{}, nil
	}
	m, ok := normalize(v).(map[string]any)
	if !ok {
		return nil, errors.New("parse: the document must be a mapping")
	}
	return m, nil
}

// normalize turns yaml.v3 output into the tree types (map[string]any with
// string keys everywhere).
func normalize(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = normalize(e)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[fmt.Sprint(k)] = normalize(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = normalize(e)
		}
		return out
	}
	return v
}

// patch returns base with p applied: a value sets, an explicit nil removes
// (a scalar or a whole subtree), an absent key stays. Non-empty maps merge
// recursively; an empty map is an explicit empty value and replaces;
// anything else replaces. Inputs are not modified.
func patch(base, p map[string]any) map[string]any {
	out := clone(base)
	for k, pv := range p {
		if pv == nil {
			delete(out, k)
			continue
		}
		pm, pIsMap := pv.(map[string]any)
		bm, bIsMap := out[k].(map[string]any)
		if pIsMap && bIsMap && len(pm) > 0 {
			out[k] = patch(bm, pm)
			continue
		}
		if pIsMap {
			out[k] = patch(map[string]any{}, pm) // drops nulls inside
			continue
		}
		out[k] = cloneValue(pv)
	}
	return out
}

// merge overlays high on low. Nulls in high (only whole-document layers
// keep them) are kept as values, not removals: they override lower layers.
func merge(low, high map[string]any) map[string]any {
	out := clone(low)
	for k, hv := range high {
		hm, hIsMap := hv.(map[string]any)
		lm, lIsMap := out[k].(map[string]any)
		if hIsMap && lIsMap && len(hm) > 0 {
			out[k] = merge(lm, hm)
			continue
		}
		out[k] = cloneValue(hv)
	}
	return out
}

func clone(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneValue(v)
	}
	return out
}

func cloneValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return clone(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = cloneValue(e)
		}
		return out
	}
	return v
}

// flatten maps every leaf to its dotted key. A leaf is a non-map value or an
// empty map (so "a: {}" is present).
func flatten(m map[string]any) map[string]any {
	out := map[string]any{}
	var walk func(prefix string, m map[string]any)
	walk = func(prefix string, m map[string]any) {
		for k, v := range m {
			key := join(prefix, k)
			if sub, ok := v.(map[string]any); ok && len(sub) > 0 {
				walk(key, sub)
				continue
			}
			out[key] = v
		}
	}
	walk("", m)
	return out
}

func join(prefix, k string) string {
	if prefix == "" {
		return k
	}
	return prefix + "." + k
}

// lookup returns the value (leaf or subtree) at key; "" is the whole tree.
func lookup(m map[string]any, key string) (any, bool) {
	if key == "" {
		return m, true
	}
	var cur any = m
	for _, part := range strings.Split(key, ".") {
		cm, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = cm[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// setPath sets key to v, creating intermediate maps (replacing a scalar on
// the way).
func setPath(m map[string]any, key string, v any) {
	parts := strings.Split(key, ".")
	cur := m
	for _, part := range parts[:len(parts)-1] {
		next, ok := cur[part].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[part] = next
		}
		cur = next
	}
	cur[parts[len(parts)-1]] = v
}

// deletePath removes key; reports whether it existed.
func deletePath(m map[string]any, key string) bool {
	parts := strings.Split(key, ".")
	cur := m
	for _, part := range parts[:len(parts)-1] {
		next, ok := cur[part].(map[string]any)
		if !ok {
			return false
		}
		cur = next
	}
	last := parts[len(parts)-1]
	if _, ok := cur[last]; !ok {
		return false
	}
	delete(cur, last)
	return true
}
