package netfw

import (
	"fmt"
	"os/exec"
	"strings"
)

// Runner runs one iptables command (faked in tests).
type Runner func(args ...string) (string, error)

// IPTables runs the host's iptables (nft or legacy, whichever is installed).
func IPTables(args ...string) (string, error) {
	out, err := exec.Command("iptables", append([]string{"-w"}, args...)...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("iptables %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// Apply installs the rules without a window where runners are unfiltered:
// each chain is built under a ".new" name, the jump is pointed at it, then
// the old chain is replaced. Idempotent.
func Apply(run Runner, forward, host, jumps []Rule) error {
	for _, c := range []struct {
		name  string
		rules []Rule
		jump  Rule
	}{{ChainForward, forward, jumps[0]}, {ChainHost, host, jumps[1]}} {
		if err := applyChain(run, c.name, c.rules, c.jump); err != nil {
			return err
		}
	}
	for i, old := range legacyChains {
		dropChain(run, jumps[i], old)
	}
	return nil
}

// dropChain removes chain old and every jump to it from jump's parent
// chain, whatever the jump matched on. Called after the current chain is
// in, so the bridge stays filtered.
func dropChain(run Runner, jump Rule, old string) {
	if _, err := run("-S", old); err != nil {
		return // not there
	}
	parent := jump[0]
	out, _ := run("-S", parent)
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) > 2 && f[0] == "-A" && f[1] == parent && f[len(f)-2] == "-j" && f[len(f)-1] == old {
			_, _ = run(append(Rule{"-D"}, f[1:]...)...)
		}
	}
	_, _ = run("-F", old)
	_, _ = run("-X", old)
}

// applyChain swaps one chain in: build <name>-NEW, point the jump at it,
// rebuild <name>, point the jump back, drop <name>-NEW.
func applyChain(run Runner, name string, rules []Rule, jump Rule) error {
	tmp := name + "-NEW"
	if err := fillChain(run, tmp, rules, true); err != nil {
		return err
	}
	// point the jump at the new chain (insert first, then drop the old jump)
	parent, match := jump[0], jump[1:len(jump)-1]
	newJump := append(append(Rule{parent}, match...), tmp)
	if _, err := run(append(Rule{"-I", parent, "1"}, newJump[1:]...)...); err != nil {
		return err
	}
	oldJump := append(append(Rule{parent}, match...), name)
	deleteAll(run, oldJump)
	// rebuild the real chain, swap jumps back, drop the temporary one
	if err := fillChain(run, name, rules, false); err != nil {
		return err
	}
	if _, err := run(append(Rule{"-I", parent, "1"}, oldJump[1:]...)...); err != nil {
		return err
	}
	deleteAll(run, newJump)
	_, _ = run("-F", tmp)
	_, _ = run("-X", tmp)
	return nil
}

// fillChain creates (if missing) and flushes chain, then appends rules. With
// retarget, each rule's chain argument (index 1) is replaced by chain on a
// copy; otherwise rules run as given.
func fillChain(run Runner, chain string, rules []Rule, retarget bool) error {
	_, _ = run("-N", chain)
	if _, err := run("-F", chain); err != nil {
		return err
	}
	for _, r := range rules {
		if retarget {
			r = append(Rule{}, r...)
			r[1] = chain
		}
		if _, err := run(r...); err != nil {
			return err
		}
	}
	return nil
}

// deleteAll runs "-D rule" until it fails (no copy of the rule left).
func deleteAll(run Runner, rule Rule) {
	for {
		if _, err := run(append(Rule{"-D"}, rule...)...); err != nil {
			return
		}
	}
}

// Check verifies the installed chains equal the generated rules and the
// jumps are present (for -check).
func Check(run Runner, forward, host, jumps []Rule) error {
	for _, c := range []struct {
		name  string
		rules []Rule
	}{{ChainForward, forward}, {ChainHost, host}} {
		out, err := run("-S", c.name)
		if err != nil {
			return fmt.Errorf("chain %s missing", c.name)
		}
		var got []string
		for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
			if strings.HasPrefix(l, "-A ") {
				got = append(got, normalize(l))
			}
		}
		var want []string
		for _, r := range c.rules {
			want = append(want, normalize(strings.Join(r, " ")))
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			return fmt.Errorf("chain %s differs from the generated rules:\n have: %s\n want: %s", c.name, strings.Join(got, "\n       "), strings.Join(want, "\n       "))
		}
	}
	for _, j := range jumps {
		if _, err := run(append(Rule{"-C"}, j...)...); err != nil {
			return fmt.Errorf("jump %s missing", strings.Join(j, " "))
		}
	}
	return nil
}

// Missing returns the rules of want (all in one chain) that are not
// installed (drift check, rfc GHA-018: another daemon on the same runner
// network may rewrite the chain). An unreadable chain (no CAP_NET_ADMIN,
// iptables missing) is an error: unknown, not missing.
func Missing(run Runner, want []Rule) ([]Rule, error) {
	if len(want) == 0 {
		return nil, nil
	}
	out, err := run("-S", want[0][1])
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		have[normalize(l)] = true
	}
	var miss []Rule
	for _, r := range want {
		if !have[normalize(strings.Join(r, " "))] {
			miss = append(miss, r)
		}
	}
	return miss, nil
}

// normalize makes "iptables -S" output comparable with generated rules
// (iptables adds /32, "-m udp", reorders conntrack states).
func normalize(l string) string {
	f := strings.Fields(l)
	var out []string
	for i := 0; i < len(f); i++ {
		switch {
		case f[i] == "-m" && i+1 < len(f) && (f[i+1] == "tcp" || f[i+1] == "udp"):
			i++
			continue
		case f[i] == "-d" && i+1 < len(f) && !strings.Contains(f[i+1], "/"):
			out = append(out, "-d", f[i+1]+"/32")
			i++
			continue
		case f[i] == "--ctstate" && i+1 < len(f):
			out = append(out, "--ctstate", "ESTABLISHED,RELATED")
			i++
			continue
		}
		out = append(out, f[i])
	}
	return strings.Join(out, " ")
}
