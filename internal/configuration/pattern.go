package configuration

import "strings"

// AnyKey matches every key (OnChange, Keys).
const AnyKey = "**"

// match reports whether key matches pattern: segments separated by ".",
// "*" matches exactly one segment, "**" any number (including none). A
// pattern also matches every key below what it names: "profiles.*" matches
// "profiles.a.maxRunners" (something in profile a changed).
func match(pattern, key string) bool {
	if pattern == AnyKey {
		return true
	}
	return matchSegs(strings.Split(pattern, "."), strings.Split(key, "."))
}

func matchSegs(p, k []string) bool {
	for len(p) > 0 {
		switch p[0] {
		case "**":
			if len(p) == 1 {
				return true
			}
			for i := 0; i <= len(k); i++ {
				if matchSegs(p[1:], k[i:]) {
					return true
				}
			}
			return false
		case "*":
			if len(k) == 0 {
				return false
			}
		default:
			if len(k) == 0 || p[0] != k[0] {
				return false
			}
		}
		p, k = p[1:], k[1:]
	}
	return true // pattern exhausted: key is it, or below it
}

// matchAny reports whether key matches one of patterns.
func matchAny(patterns []string, key string) bool {
	for _, p := range patterns {
		if match(p, key) {
			return true
		}
	}
	return false
}
