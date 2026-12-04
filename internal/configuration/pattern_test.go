package configuration

import "testing"

func TestMatch(t *testing.T) {
	cases := []struct {
		pattern, key string
		want         bool
	}{
		{"a.b", "a.b", true},
		{"a.b", "a.b.c", true}, // subtree
		{"a.b", "a.bc", false},
		{"a.b", "a", false},
		{"a.*.c", "a.x.c", true},
		{"a.*.c", "a.x.y.c", false},
		{"a.*", "a.x", true},
		{"a.*", "a.x.y", true}, // subtree of a.x
		{"a.*", "a", false},
		{"a.**", "a", true},
		{"a.**", "a.x.y", true},
		{"a.**.z", "a.z", true},
		{"a.**.z", "a.x.y.z", true},
		{"a.**.z", "a.x.y", false},
		{"**", "anything.at.all", true},
		{"*", "one", true},
		{"*", "one.two", true},
		{"profiles.*.maxRunners", "profiles.default.maxRunners", true},
		{"profiles.*.maxRunners", "profiles.default.minRunners", false},
	}
	for _, c := range cases {
		if got := match(c.pattern, c.key); got != c.want {
			t.Errorf("match(%q, %q) = %v, want %v", c.pattern, c.key, got, c.want)
		}
	}
	if !matchAny([]string{"x", "a.*"}, "a.b") || matchAny(nil, "a") {
		t.Fatal("matchAny")
	}
}
