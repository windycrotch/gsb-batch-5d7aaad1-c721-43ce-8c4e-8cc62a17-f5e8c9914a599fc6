// Command covergate enforces the coverage floor of DEVELOPMENT.md §3.2 on a
// Go cover profile: total statement coverage >= -total, and every package
// >= its floor in the floors file (default -package). Packages listed with a
// lower floor need a reason (thin wiring, host-only code); a package listed
// that no longer exists, or whose floor is far below its coverage, fails too,
// so floors only go up.
//
// Usage: go test -coverprofile=c.out ./... && covergate -profile c.out -floors f
//
// Floors file: "<package path suffix> <percent> <reason>" per line, # comments.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
)

// counts per package: statements, covered statements.
type counts struct{ stmts, covered int }

func (c counts) pct() float64 {
	if c.stmts == 0 {
		return 100
	}
	return 100 * float64(c.covered) / float64(c.stmts)
}

// floor is one entry of the floors file.
type floor struct {
	pct    float64
	reason string
}

func main() {
	profile := flag.String("profile", "", "go test -coverprofile output")
	floorsFile := flag.String("floors", "", "per-package floors with reasons")
	total := flag.Float64("total", 80, "minimum total coverage (percent)")
	pkg := flag.Float64("package", 80, "minimum per-package coverage unless listed in -floors")
	slack := flag.Float64("slack", 10, "a listed floor this far below actual coverage is stale (raise it)")
	flag.Parse()
	ok, err := run(*profile, *floorsFile, gate{*total, *pkg, *slack}, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if !ok {
		os.Exit(1)
	}
}

// gate: the thresholds.
type gate struct{ total, pkg, slack float64 }

func run(profilePath, floorsPath string, g gate, w io.Writer) (bool, error) {
	pf, err := os.Open(profilePath)
	if err != nil {
		return false, err
	}
	defer pf.Close()
	byPkg, err := parseProfile(pf)
	if err != nil {
		return false, err
	}
	floors, err := readFloors(floorsPath)
	if err != nil {
		return false, err
	}
	return check(byPkg, floors, g, w), nil
}

// parseProfile sums statements per package from a cover profile. Blocks are
// deduplicated (the same block appears once per test binary with -coverpkg).
func parseProfile(r io.Reader) (map[string]counts, error) {
	type block struct{ stmts, hits int }
	blocks := map[string]block{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "mode:") || line == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 3 {
			return nil, fmt.Errorf("bad profile line %q", line)
		}
		n, err1 := strconv.Atoi(f[1])
		hits, err2 := strconv.Atoi(f[2])
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("bad profile line %q", line)
		}
		b := blocks[f[0]]
		b.stmts, b.hits = n, b.hits+hits
		blocks[f[0]] = b
	}
	out := map[string]counts{}
	for pos, b := range blocks {
		file := pos[:strings.LastIndex(pos, ":")]
		pkg := file[:strings.LastIndex(file, "/")]
		c := out[pkg]
		c.stmts += b.stmts
		if b.hits > 0 {
			c.covered += b.stmts
		}
		out[pkg] = c
	}
	return out, sc.Err()
}

func readFloors(path string) (map[string]floor, error) {
	out := map[string]floor{}
	if path == "" {
		return out, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, " ", 3)
		p, err := strconv.ParseFloat(strings.TrimSuffix(parts[min(1, len(parts)-1)], "%"), 64)
		if len(parts) < 3 || err != nil {
			return nil, fmt.Errorf("%s: %q: want \"<package> <percent> <reason>\"", path, line)
		}
		out[parts[0]] = floor{pct: p, reason: parts[2]}
	}
	return out, sc.Err()
}

// check prints one line per package and the total; false on any failure.
func check(byPkg map[string]counts, floors map[string]floor, g gate, w io.Writer) bool {
	pkgs := make([]string, 0, len(byPkg))
	var all counts
	for p, c := range byPkg {
		pkgs = append(pkgs, p)
		all.stmts += c.stmts
		all.covered += c.covered
	}
	sort.Strings(pkgs)
	ok, used := true, map[string]bool{}
	for _, p := range pkgs {
		key, fl, listed := lookup(floors, p)
		used[key] = listed
		ok = checkPackage(w, pkgResult{p, byPkg[p].pct(), fl, listed}, g) && ok
	}
	for k := range floors {
		if !used[k] {
			fmt.Fprintf(w, "STALE floor %q matches no package; remove it\n", k)
			ok = false
		}
	}
	status := "ok"
	if all.pct() < g.total {
		status, ok = "FAIL", false
	}
	fmt.Fprintf(w, "%-4s total %.1f%% (floor %.0f%%)\n", status, all.pct(), g.total)
	return ok
}

// pkgResult: one package's coverage and its listed floor (if any).
type pkgResult struct {
	p      string
	pct    float64
	fl     floor
	listed bool
}

func checkPackage(w io.Writer, r pkgResult, g gate) bool {
	p, pct, fl, listed := r.p, r.pct, r.fl, r.listed
	min := g.pkg
	if listed {
		min = fl.pct
	}
	switch {
	case pct < min:
		fmt.Fprintf(w, "FAIL %s %.1f%% < floor %.0f%%\n", p, pct, min)
		return false
	case listed && pct-fl.pct > g.slack:
		fmt.Fprintf(w, "STALE %s %.1f%%: listed floor %.0f%% is too low, raise it (or drop the entry)\n", p, pct, fl.pct)
		return false
	case listed:
		fmt.Fprintf(w, "ok   %s %.1f%% (floor %.0f%%: %s)\n", p, pct, fl.pct, fl.reason)
	default:
		fmt.Fprintf(w, "ok   %s %.1f%%\n", p, pct)
	}
	return true
}

// lookup finds the floor whose key is a path suffix of pkg.
func lookup(floors map[string]floor, pkg string) (string, floor, bool) {
	for k, f := range floors {
		if pkg == k || strings.HasSuffix(pkg, "/"+k) {
			return k, f, true
		}
	}
	return "", floor{}, false
}
