package configuration

import (
	"reflect"
	"testing"
)

func doc(t *testing.T, y string) map[string]any {
	t.Helper()
	m, err := parseDoc([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestParseDocNormalizes(t *testing.T) {
	m := doc(t, "a:\n  b: 1\n  c: [x, y]\nn: ~\n")
	if !reflect.DeepEqual(m["a"], map[string]any{"b": 1, "c": []any{"x", "y"}}) {
		t.Fatalf("a = %#v", m["a"])
	}
	if v, ok := m["n"]; !ok || v != nil {
		t.Fatalf("null kept as explicit nil: %#v %v", v, ok)
	}
	if _, err := parseDoc([]byte("a: [unclosed")); err == nil {
		t.Fatal("unparsable accepted")
	}
	if _, err := parseDoc([]byte("- a\n- b\n")); err == nil {
		t.Fatal("top-level list accepted")
	}
	if m, err := parseDoc(nil); err != nil || len(m) != 0 {
		t.Fatalf("empty doc: %v %v", m, err)
	}
}

func TestPatch(t *testing.T) {
	base := doc(t, "a: {b: 1, c: 2}\nkeep: k\nlist: [1, 2]\n")
	p := doc(t, "a: {b: 10, c: ~}\nnew: n\nlist: [3]\n")
	got := patch(base, p)
	want := doc(t, "a: {b: 10}\nkeep: k\nnew: n\nlist: [3]\n")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("patch\n got %#v\nwant %#v", got, want)
	}
	// subtree removal, and base untouched (patch copies)
	got = patch(base, doc(t, "a: ~\n"))
	if _, ok := got["a"]; ok {
		t.Fatalf("subtree not removed: %#v", got)
	}
	if _, ok := base["a"]; !ok {
		t.Fatal("patch mutated its input")
	}
	// explicit empty is a value, not a removal; an empty map replaces
	got = patch(base, doc(t, "list: []\nkeep: \"\"\na: {}\n"))
	if !reflect.DeepEqual(got["list"], []any{}) || got["keep"] != "" || !reflect.DeepEqual(got["a"], map[string]any{}) {
		t.Fatalf("explicit empty: %#v", got)
	}
}

func TestMergeLayers(t *testing.T) {
	low := doc(t, "a: {b: 1, c: 1}\nx: low\n")
	high := doc(t, "a: {c: 2}\ny: high\n")
	got := merge(low, high)
	want := doc(t, "a: {b: 1, c: 2}\nx: low\ny: high\n")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("merge\n got %#v\nwant %#v", got, want)
	}
}

func TestFlattenAndLookup(t *testing.T) {
	m := doc(t, "a: {b: 1, c: {d: x}}\ne: [1]\nempty: {}\n")
	flat := flatten(m)
	for k, v := range map[string]any{"a.b": 1, "a.c.d": "x", "e": []any{1}} {
		if !reflect.DeepEqual(flat[k], v) {
			t.Fatalf("%s = %#v", k, flat[k])
		}
	}
	if _, ok := flat["empty"]; !ok {
		t.Fatal("an empty map is a leaf (present)")
	}
	if v, ok := lookup(m, "a.c"); !ok || !reflect.DeepEqual(v, map[string]any{"d": "x"}) {
		t.Fatalf("lookup subtree: %#v %v", v, ok)
	}
	if _, ok := lookup(m, "a.b.z"); ok {
		t.Fatal("lookup through a scalar")
	}
	if _, ok := lookup(m, ""); !ok {
		t.Fatal("empty key is the root")
	}
}

func TestSetPath(t *testing.T) {
	m := map[string]any{}
	setPath(m, "a.b.c", 1)
	setPath(m, "a.d", 2)
	if !reflect.DeepEqual(m, doc(t, "a: {b: {c: 1}, d: 2}\n")) {
		t.Fatalf("setPath: %#v", m)
	}
	setPath(m, "a.b", 3) // replaces the subtree
	if v, _ := lookup(m, "a.b"); v != 3 {
		t.Fatalf("replace: %#v", m)
	}
	if !deletePath(m, "a.d") || deletePath(m, "a.zz") {
		t.Fatal("deletePath")
	}
	if !reflect.DeepEqual(m, doc(t, "a: {b: 3}\n")) {
		t.Fatalf("after delete: %#v", m)
	}
}
