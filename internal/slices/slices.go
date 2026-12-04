// Package slices creates the systemd slices that cap all runners together
// (rfc GHA-009): runbox-runners.slice (root limits) and one sub-slice per
// profile, runbox-runners-<profile>.slice (profile limits). Runners are started
// with --cgroup-parent=<profile slice>.
//
// Slices are transient units written as drop-in files under
// /run/systemd/system (gone on reboot, recreated at daemon start), then
// started with systemctl.
package slices

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Root is the slice holding all runners.
const Root = "runbox-runners.slice"

// Limits for one slice (0 = none).
type Limits struct {
	CPUs     float64
	MemoryMB int64
	// Protection (rfc GHA-011): MemoryLowMB on the slice (-1 = infinity:
	// pass the parent's protection down to the runners, which claim it
	// with their own memory.low); CPUWeight vs the slice's siblings.
	MemoryLowMB int64
	CPUWeight   int64
}

// Exec runs systemctl (faked in tests).
type Exec func(args ...string) error

var reSafe = regexp.MustCompile(`[^a-zA-Z0-9_]`)

// ProfileSlice is the slice name of a profile. systemd nests by dashes:
// runbox-runners-<x>.slice is a child of runbox-runners.slice, so the profile
// part must contain no dashes ("-" -> "_").
func ProfileSlice(profile string) string {
	return "runbox-runners-" + reSafe.ReplaceAllString(profile, "_") + ".slice"
}

// Dir is where unit files go (overridable in tests).
var Dir = "/run/systemd/system"

// Ensure writes the slice units and (re)starts them.
func Ensure(x Exec, root Limits, profiles map[string]Limits) (map[string]string, error) {
	units := map[string]string{Root: unit("All runbox runners", root)}
	names := map[string]string{}
	for p, l := range profiles {
		n := ProfileSlice(p)
		if prev, dup := names[n]; dup && prev != p {
			return nil, fmt.Errorf("profiles %q and %q map to the same slice %s", prev, p, n)
		}
		names[n] = p
		units[n] = unit("runbox runners of profile "+p, l)
	}
	if err := os.MkdirAll(Dir, 0o755); err != nil {
		return nil, err
	}
	for n, body := range units {
		if err := os.WriteFile(filepath.Join(Dir, n), []byte(body), 0o644); err != nil {
			return nil, err
		}
	}
	if err := x("daemon-reload"); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for n := range units {
		if err := x("restart", n); err != nil {
			return nil, err
		}
	}
	for n, p := range names {
		out[p] = n
	}
	return out, nil
}

func unit(desc string, l Limits) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# managed by runbox (rfc GHA-009); rewritten at every start\n[Unit]\nDescription=%s\n\n[Slice]\n", desc)
	if l.CPUs > 0 {
		fmt.Fprintf(&b, "CPUQuota=%s%%\n", strconv.FormatFloat(l.CPUs*100, 'f', -1, 64))
	}
	if l.MemoryMB > 0 {
		fmt.Fprintf(&b, "MemoryMax=%dM\nMemorySwapMax=0\n", l.MemoryMB)
	}
	switch {
	case l.MemoryLowMB < 0:
		b.WriteString("MemoryLow=infinity\n")
	case l.MemoryLowMB > 0:
		fmt.Fprintf(&b, "MemoryLow=%dM\n", l.MemoryLowMB)
	}
	if l.CPUWeight > 0 {
		fmt.Fprintf(&b, "CPUWeight=%d\n", l.CPUWeight)
	}
	b.WriteString("CPUAccounting=yes\nMemoryAccounting=yes\nIOAccounting=yes\n")
	return b.String()
}
