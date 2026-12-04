package regcache

import (
	"fmt"
	"regexp"
	"time"
)

// Rule overrides cache settings for images whose "<registry>/<repo>" matches
// (rfc GHA-010). Zero/nil fields keep the defaults.
type Rule struct {
	Name            string // for metrics/logs: "<index>:<match>"
	Match           *regexp.Regexp
	MaxAge          time.Duration // 0 = default
	Pin             bool
	StaleOnError    *bool
	StaleMaxAge     time.Duration // 0 = default
	UpstreamTimeout time.Duration // 0 = default
	NoCache         bool
}

// Settings are the effective per-image settings.
type Settings struct {
	Rule            string // matched rule name, "default" if none
	MaxAge          time.Duration
	Pin             bool
	StaleOnError    bool
	StaleMaxAge     time.Duration
	UpstreamTimeout time.Duration
	Cache           bool
}

// Rules resolves per-image settings. The zero value applies only defaults.
type Rules struct {
	Default Settings
	List    []Rule
}

// DefaultRule names images no rule matched.
const DefaultRule = "default"

// For returns the settings for "<registry>/<repo>" (first matching rule).
func (r *Rules) For(key string) Settings {
	if r == nil {
		return Settings{Rule: DefaultRule, Cache: true}
	}
	for _, x := range r.List {
		if x.Match.MatchString(key) {
			s := r.Default
			s.Rule = x.Name
			if x.Pin {
				s.Pin, s.MaxAge = true, 0
			} else if x.MaxAge > 0 {
				s.MaxAge = x.MaxAge
			}
			if x.StaleOnError != nil {
				s.StaleOnError = *x.StaleOnError
			}
			if x.StaleMaxAge > 0 {
				s.StaleMaxAge = x.StaleMaxAge
			}
			if x.UpstreamTimeout > 0 {
				s.UpstreamTimeout = x.UpstreamTimeout
			}
			if x.NoCache {
				s.Cache = false
			}
			return s
		}
	}
	return r.Default
}

// RuleName builds the stable name of rule i (metrics label).
func RuleName(i int, match string) string { return fmt.Sprintf("%d:%s", i, match) }

// stronger reports whether a protects an object at least as long as b
// (pin > longer maxAge). Shared objects follow the strongest of their users.
func stronger(a, b Settings) bool {
	switch {
	case a.Pin != b.Pin:
		return a.Pin
	default:
		return a.MaxAge >= b.MaxAge
	}
}
