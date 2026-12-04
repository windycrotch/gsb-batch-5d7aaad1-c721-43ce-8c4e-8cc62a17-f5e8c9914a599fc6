package regcache

import (
	"fmt"
	"strconv"
	"strings"
)

// Default cap rule (rfc GHA-006 §5): min(50 GiB, 30 % of the filesystem,
// 50 % of its free space at first start). A configured value always wins.
const (
	DefaultLimitFixed  int64 = 50 << 30
	DefaultLimitTotalP       = 30
	DefaultLimitFreeP        = 50
)

// LimitDecision explains how the cache limit was chosen (logged at start).
type LimitDecision struct {
	Limit      int64
	Source     string // "configured" | "fixed" | "percent-of-total" | "percent-of-free"
	Configured int64
	Fixed      int64
	OfTotal    int64
	OfFree     int64
	Total      int64
	Free       int64
}

func (d LimitDecision) String() string {
	if d.Source == "configured" {
		return fmt.Sprintf("limit %s (configured)", HumanBytes(d.Limit))
	}
	return fmt.Sprintf("limit %s = %s (candidates: fixed %s, %d%% of %s total = %s, %d%% of %s free = %s)",
		HumanBytes(d.Limit), d.Source, HumanBytes(d.Fixed), DefaultLimitTotalP, HumanBytes(d.Total), HumanBytes(d.OfTotal),
		DefaultLimitFreeP, HumanBytes(d.Free), HumanBytes(d.OfFree))
}

// DecideLimit applies the default rule. configured > 0 wins. total/free are
// the cache filesystem's sizes in bytes.
func DecideLimit(configured, total, free int64) LimitDecision {
	d := LimitDecision{Configured: configured, Fixed: DefaultLimitFixed, Total: total, Free: free,
		OfTotal: total * DefaultLimitTotalP / 100, OfFree: free * DefaultLimitFreeP / 100}
	if configured > 0 {
		d.Limit, d.Source = configured, "configured"
		return d
	}
	d.Limit, d.Source = d.Fixed, "fixed"
	if d.OfTotal > 0 && d.OfTotal < d.Limit {
		d.Limit, d.Source = d.OfTotal, "percent-of-total"
	}
	if d.OfFree > 0 && d.OfFree < d.Limit {
		d.Limit, d.Source = d.OfFree, "percent-of-free"
	}
	return d
}

// ParseBytes parses sizes like "50GiB", "512MiB", "10G", "1500000", "2TB".
// Binary suffixes (KiB, MiB, GiB, TiB) are powers of 1024; decimal ones
// (KB/K, MB/M, GB/G, TB/T) powers of 1000. Empty or "0" = 0.
func ParseBytes(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" {
		return 0, nil
	}
	units := []struct {
		suf string
		mul int64
	}{
		{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10},
		{"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3},
		{"T", 1e12}, {"G", 1e9}, {"M", 1e6}, {"K", 1e3}, {"B", 1},
	}
	for _, u := range units {
		if strings.HasSuffix(s, u.suf) {
			n, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(s, u.suf)), 64)
			if err != nil || n < 0 {
				return 0, fmt.Errorf("bad size %q", s)
			}
			return int64(n * float64(u.mul)), nil
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("bad size %q (use e.g. 50GiB, 512MiB)", s)
	}
	return n, nil
}

// HumanBytes formats bytes with binary units.
func HumanBytes(n int64) string {
	const k = 1024
	switch {
	case n >= k*k*k*k:
		return fmt.Sprintf("%.1f TiB", float64(n)/(k*k*k*k))
	case n >= k*k*k:
		return fmt.Sprintf("%.1f GiB", float64(n)/(k*k*k))
	case n >= k*k:
		return fmt.Sprintf("%.1f MiB", float64(n)/(k*k))
	case n >= k:
		return fmt.Sprintf("%.1f KiB", float64(n)/k)
	}
	return fmt.Sprintf("%d B", n)
}
