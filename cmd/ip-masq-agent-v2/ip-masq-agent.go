/*
Copyright 2017 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"bytes"
	utiljson "encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/component-base/logs"
	"k8s.io/component-base/version/verflag"
	"k8s.io/klog/v2"
	utiliptables "k8s.io/kubernetes/pkg/util/iptables"

	"github.com/Azure/ip-masq-agent-v2/cmd/ip-masq-agent-v2/testing/fakefs"
)

const (
	linkLocalCIDR = "169.254.0.0/16"
	// RFC 4291
	linkLocalCIDRIPv6 = "fe80::/10"
	// TODO change the below to configurable flags
	// path to a yaml or json files
	configPath = "/etc/config/"
	// config files in this path must start with this to be read
	configFilePrefix = "ip-masq"

	// configReadAttempts bounds how many times a single refresh round retries
	// reading the config directory when it observes the directory changing
	// underneath it. Each attempt either yields one self-consistent snapshot or
	// is discarded entirely, so a mixed snapshot can never become configuration.
	configReadAttempts = 3
)

var (
	// name of nat chain for iptables masquerade rules
	masqChain                         utiliptables.Chain
	masqChainFlag                     = flag.String("masq-chain", "IP-MASQ-AGENT", `Name of nat chain for iptables masquerade rules.`)
	noMasqueradeAllReservedRangesFlag = flag.Bool("nomasq-all-reserved-ranges", false, "Whether to disable masquerade for all IPv4 ranges reserved by RFCs.")
	enableIPv6                        = flag.Bool("enable-ipv6", false, "Whether to enable IPv6.")
	resyncInterval                    = flag.Int("resync-interval", 60, "How often to refresh the config (in seconds)")
)

// errSnapshotUnstable marks a config read attempt whose directory view changed
// while it was being collected. It is retried; if every attempt is unstable the
// refresh round is abandoned and the previously applied configuration is kept.
var errSnapshotUnstable = errors.New("config directory changed while reading; discarding the partial read and retrying with a fresh snapshot")

// MasqConfig object
type MasqConfig struct {
	NonMasqueradeCIDRs []string `json:"nonMasqueradeCIDRs"`
	MasqLinkLocal      bool     `json:"masqLinkLocal"`
	MasqLinkLocalIPv6  bool     `json:"masqLinkLocalIPv6"`
}

// Duration - Go's JSON unmarshaler can't handle time.ParseDuration syntax when unmarshaling into time.Duration, so we do it here
type Duration time.Duration

// UnmarshalJSON ...
func (d *Duration) UnmarshalJSON(json []byte) error {
	if json[0] == '"' {
		s := string(json[1 : len(json)-1])
		t, err := time.ParseDuration(s)
		if err != nil {
			return err
		}
		*d = Duration(t)
		return nil
	}
	s := string(json)
	return fmt.Errorf("expected string value for unmarshal to field of type Duration, got %q", s)
}

// EmptyMasqConfig returns a MasqConfig with empty values
func EmptyMasqConfig() *MasqConfig {
	return &MasqConfig{
		NonMasqueradeCIDRs: make([]string, 0),
		MasqLinkLocal:      false,
		MasqLinkLocalIPv6:  false,
	}
}

// DefaultMasqConfig returns a MasqConfig with default values, intended to be used when no config is found
func DefaultMasqConfig() *MasqConfig {
	// RFC 1918 defines the private ip address space as 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16
	nonMasq := []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"}

	if *noMasqueradeAllReservedRangesFlag {
		nonMasq = append(nonMasq,
			"100.64.0.0/10",   // RFC 6598
			"192.0.0.0/24",    // RFC 6890
			"192.0.2.0/24",    // RFC 5737
			"192.88.99.0/24",  // RFC 7526
			"198.18.0.0/15",   // RFC 6815
			"198.51.100.0/24", // RFC 5737
			"203.0.113.0/24",  // RFC 5737
			"240.0.0.0/4")     // RFC 5735, Former Class E range obsoleted by RFC 3232
	}

	return &MasqConfig{
		NonMasqueradeCIDRs: nonMasq,
		MasqLinkLocal:      false,
		MasqLinkLocalIPv6:  false,
	}
}

// MasqDaemon object
type MasqDaemon struct {
	// config is the configuration currently applied to iptables and ip6tables.
	// It is only ever swapped to a newly loaded configuration after *both* rule
	// families have been successfully written from the same snapshot, so the
	// in-memory configuration always matches the rules on the node.
	config    *MasqConfig
	iptables  utiliptables.Interface
	ip6tables utiliptables.Interface
	// fs reads the configuration directory. NewMasqDaemon wires it to the real
	// filesystem; tests inject an in-memory filesystem.
	fs fakefs.FileSystem
}

// NewMasqDaemon returns a MasqDaemon with default values, including an initialized utiliptables.Interface
func NewMasqDaemon(c *MasqConfig) *MasqDaemon {
	// No longer using dbus package, see:
	// https://github.com/kubernetes/kubernetes/pull/81517

	iptables := utiliptables.New(utiliptables.ProtocolIPv4)
	ip6tables := utiliptables.New(utiliptables.ProtocolIPv6)
	return &MasqDaemon{
		config:    c,
		iptables:  iptables,
		ip6tables: ip6tables,
		fs:        fakefs.DefaultFS{},
	}
}

func main() {
	klog.InitFlags(nil)

	flag.Parse()
	masqChain = utiliptables.Chain(*masqChainFlag)

	c := DefaultMasqConfig()

	logs.InitLogs()
	defer logs.FlushLogs()

	verflag.PrintAndExitIfRequested()

	m := NewMasqDaemon(c)
	if err := m.Run(); err != nil {
		klog.Fatalf("the daemon encountered an error: %v", err)
	}
}

// Run refreshes configuration and rules until stopCh is closed (e.g. by a
// termination signal). A refresh round never terminates the process: invalid
// configuration or failed rule writes are logged and the previously applied
// configuration keeps serving until a later round succeeds. A signal is handled
// between rounds (and interrupts the inter-round sleep), so a round already in
// progress always completes and no half-written chain is left behind.
func (m *MasqDaemon) Run() error {
	return m.run(stopOnSignals())
}

// run is the signal-aware refresh loop, split out so tests can drive it with a
// plain channel instead of real OS signals.
func (m *MasqDaemon) run(stopCh <-chan struct{}) error {
	// Periodically resync to reconfigure or heal from any rule decay
	for {
		m.refreshOnce()

		select {
		case <-stopCh:
			klog.Info("termination signal received, shutting down after completing the in-progress refresh round")
			return nil
		case <-time.After(time.Duration(*resyncInterval) * time.Second):
		}
	}
}

// stopOnSignals returns a channel that is closed once the process receives
// SIGTERM or SIGINT.
func stopOnSignals() <-chan struct{} {
	stopCh := make(chan struct{})
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, os.Interrupt)
	go func() {
		<-sigCh
		signal.Stop(sigCh)
		close(stopCh)
	}()
	return stopCh
}

// refreshOnce performs a single validate-then-apply refresh round:
//  1. Load and fully validate a single, self-consistent configuration snapshot.
//     Any parse/validation error or an unstable directory view aborts the round;
//     the currently applied configuration and rules are untouched.
//  2. Build and write the IPv4 and IPv6 rules from that same snapshot. Both
//     families are committed from the identical configuration; if either write
//     fails, the previously applied configuration is restored to both families.
//
// All failures are logged with the offending file and reason and reported back,
// but they never kill the daemon: the next scheduled round retries automatically
// and converges once files are healthy again.
func (m *MasqDaemon) refreshOnce() error {
	candidate, err := m.loadConfig()
	if err != nil {
		klog.Errorf("keeping the previously applied configuration; failed to load a valid configuration snapshot this round: %v", err)
		return err
	}

	json, _ := utiljson.Marshal(candidate)
	klog.V(2).Infof("using config: %s", string(json))

	// Keep a deep copy of the configuration currently applied so a failed
	// write to either family can restore both families to the known-good state.
	// A shallow assignment would share the CIDR backing slice with the live
	// config and make rollback restore the very candidate that failed.
	previous := m.config.clone()
	m.config = candidate.clone()

	if err := m.applyMasqRules(m.iptables, false); err != nil {
		klog.Errorf("keeping the previously applied configuration; failed to write IPv4 masquerade rules, restoring the previous rules: %v", err)
		m.restorePreviousRules(previous)
		return fmt.Errorf("failed to apply IPv4 masquerade rules: %w", err)
	}

	if err := m.applyMasqRules(m.ip6tables, true); err != nil {
		klog.Errorf("keeping the previously applied configuration; failed to write IPv6 masquerade rules, restoring the previous rules: %v", err)
		m.restorePreviousRules(previous)
		return fmt.Errorf("failed to apply IPv6 masquerade rules: %w", err)
	}

	return nil
}

// clone returns an independent copy of the configuration, including a fresh
// backing slice for the CIDRs, so callers can mutate one copy without aliasing
// the other.
func (c *MasqConfig) clone() *MasqConfig {
	if c == nil {
		return nil
	}
	cidrs := make([]string, len(c.NonMasqueradeCIDRs))
	copy(cidrs, c.NonMasqueradeCIDRs)
	return &MasqConfig{
		NonMasqueradeCIDRs: cidrs,
		MasqLinkLocal:      c.MasqLinkLocal,
		MasqLinkLocalIPv6:  c.MasqLinkLocalIPv6,
	}
}

// restorePreviousRules rewrites both address families from the previously
// applied configuration and points the daemon back at it. It must take the
// previous configuration explicitly because m.config has already been swapped
// to the candidate by the time a write failure is observed. Rollback failures
// are only logged: the failed iptables-restore call was itself atomic and left
// the kernel table unchanged, so a best-effort re-apply cannot make it worse.
func (m *MasqDaemon) restorePreviousRules(previous *MasqConfig) {
	m.config = previous
	if err := m.applyMasqRules(m.iptables, false); err != nil {
		klog.Errorf("failed to restore previous IPv4 masquerade rules: %v", err)
	}
	if *enableIPv6 {
		if err := m.applyMasqRules(m.ip6tables, true); err != nil {
			klog.Errorf("failed to restore previous IPv6 masquerade rules: %v", err)
		}
	}
}

// loadConfig returns a validated configuration built from one consistent
// snapshot of the configuration directory. Transient "directory changed under
// us" failures are retried with a fresh snapshot; hard parse/validation errors
// are returned immediately so the caller keeps the old configuration.
func (m *MasqDaemon) loadConfig() (*MasqConfig, error) {
	var lastErr error
	for attempt := 1; attempt <= configReadAttempts; attempt++ {
		c, err := m.syncConfig(m.fs)
		if err == nil {
			return c, nil
		}
		lastErr = err
		if !errors.Is(err, errSnapshotUnstable) {
			// Invalid file contents or a genuinely unreadable directory:
			// retrying cannot help within the same round.
			return nil, err
		}
		klog.Warningf("configuration snapshot attempt %d/%d was inconsistent and will be retried: %v", attempt, configReadAttempts, err)
	}
	return nil, lastErr
}

// configFileSnapshot is one prefixed entry of a config directory listing at a
// single point in time. Two listings are considered the same view only if every
// entry's identity and metadata matches.
type configFileSnapshot struct {
	name string
	info os.FileInfo
}

// Syncs the config to the files under ConfigPath, or uses defaults if no
// correctly prefixed file exists. The returned configuration is built from a
// single directory snapshot: the directory is listed before and after the
// files are read, and any change between the two listings makes the whole
// attempt fail with errSnapshotUnstable (wrapped), so reads taken at different
// times can never be merged into one configuration. Parse/validation errors of
// individual files are hard failures naming the offending file and reason.
// The daemon's active configuration is only replaced on success.
func (m *MasqDaemon) syncConfig(fs fakefs.FileSystem) (*MasqConfig, error) {
	before, err := readDirSnapshot(fs, configPath)
	if err != nil {
		// A directory that cannot be opened (e.g. it does not exist yet) is not
		// a mid-read mutation; surface it directly.
		return nil, fmt.Errorf("failed to read config directory, error: %w", err)
	}

	c := EmptyMasqConfig()
	configAdded := false
	for _, snap := range before {
		name := snap.name
		klog.V(2).Infof("syncing config file %q at %q", name, configPath)
		raw, err := fs.ReadFile(filepath.Join(configPath, name))
		if err != nil {
			// A hard read failure (I/O error, permissions, ...) aborts the
			// round and keeps the old config. Mid-read directory replacements are
			// detected by the before/after listing comparison below instead.
			return nil, fmt.Errorf("failed to read config file %q, error: %w", name, err)
		}

		json, err := utilyaml.ToJSON(raw)
		if err != nil {
			return nil, fmt.Errorf("failed to convert config file %q to JSON, error: %w", name, err)
		}

		var newConfig MasqConfig
		if err := utiljson.Unmarshal(json, &newConfig); err != nil {
			return nil, fmt.Errorf("failed to unmarshal config file %q, error: %w", name, err)
		}

		if err := newConfig.validate(); err != nil {
			return nil, fmt.Errorf("config file %q is invalid: %w", name, err)
		}

		c.merge(&newConfig)
		configAdded = true
	}

	// Re-list the directory. Any difference between the two listings means the
	// directory changed during the read, so this attempt cannot be trusted.
	after, err := readDirSnapshot(fs, configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to re-read config directory after reading files, error: %w (%w)", err, errSnapshotUnstable)
	}
	if !sameSnapshot(before, after) {
		return nil, fmt.Errorf("config directory listing changed between reads (%w)", errSnapshotUnstable)
	}

	if !configAdded {
		// no valid config files found, use defaults
		c = DefaultMasqConfig()
		klog.V(2).Infof("no valid config files found at %q, using default values", configPath)
	}

	return c, nil
}

// readDirSnapshot lists configPath and returns the prefixed entries with their
// metadata, sorted by name so snapshots can be compared deterministically.
func readDirSnapshot(fs fakefs.FileSystem, dir string) ([]configFileSnapshot, error) {
	entries, err := fs.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	snapshots := make([]configFileSnapshot, 0, len(entries))
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), configFilePrefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, fmt.Errorf("failed to stat config file %q: %w (%w)", entry.Name(), err, errSnapshotUnstable)
		}
		snapshots = append(snapshots, configFileSnapshot{name: entry.Name(), info: info})
	}
	sort.Slice(snapshots, func(i, j int) bool { return snapshots[i].name < snapshots[j].name })
	return snapshots, nil
}

// sameSnapshot reports whether two directory listings describe the same set of
// prefixed files with identical metadata. File size and modification time change
// whenever a file is replaced, and name/IsDir/Mode catch renames and swaps with
// directories; keeping this metadata-only also makes the check work with the
// in-memory filesystems used in tests.
func sameSnapshot(a, b []configFileSnapshot) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].name != b[i].name || !sameFileInfo(a[i].info, b[i].info) {
			return false
		}
	}
	return true
}

func sameFileInfo(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Name() == b.Name() &&
		a.Size() == b.Size() &&
		a.Mode() == b.Mode() &&
		a.ModTime().Equal(b.ModTime()) &&
		a.IsDir() == b.IsDir()
}

func (c *MasqConfig) validate() error {
	// limit to 64 CIDRs (excluding link-local) to protect against really bad mistakes
	n := len(c.NonMasqueradeCIDRs)
	if n > 64 {
		return fmt.Errorf("the daemon can only accept up to 64 CIDRs (excluding link-local), but got %d CIDRs (excluding link local)", n)
	}
	// check CIDRs are valid
	for _, cidr := range c.NonMasqueradeCIDRs {
		err := validateCIDR(cidr)
		if err != nil {
			return err
		}
		// can't configure ipv6 cidr if ipv6 is not enabled
		if !*enableIPv6 && isIPv6CIDR(cidr) {
			return fmt.Errorf("ipv6 is not enabled, but ipv6 cidr %s provided. Enable ipv6 using --enable-ipv6 agent flag", cidr)
		}
	}
	return nil
}

// merge combines the existing MasqConfig with newConfig. The bools are OR'd together.
func (c *MasqConfig) merge(newConfig *MasqConfig) {
	if newConfig.NonMasqueradeCIDRs != nil && len(newConfig.NonMasqueradeCIDRs) > 0 {
		c.NonMasqueradeCIDRs = mergeCIDRs(c.NonMasqueradeCIDRs, newConfig.NonMasqueradeCIDRs)
	}

	c.MasqLinkLocal = c.MasqLinkLocal || newConfig.MasqLinkLocal
	c.MasqLinkLocalIPv6 = c.MasqLinkLocalIPv6 || newConfig.MasqLinkLocalIPv6
}

// mergeCIDRS merges two slices of CIDRs into one, ignoring duplicates
func mergeCIDRs(cidrs1, cidrs2 []string) []string {
	cidrsSet := map[string]struct{}{}

	for _, cidr := range cidrs1 {
		cidrsSet[cidr] = struct{}{}
	}

	for _, cidr := range cidrs2 {
		cidrsSet[cidr] = struct{}{}
	}

	var cidrsList []string
	for cidr := range cidrsSet {
		cidrsList = append(cidrsList, cidr)
	}

	return cidrsList
}

const cidrParseErrFmt = "CIDR %q could not be parsed, %v"
const cidrAlignErrFmt = "CIDR %q is not aligned to a CIDR block, ip: %q network: %q"

func validateCIDR(cidr string) error {
	// parse test
	ip, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return fmt.Errorf(cidrParseErrFmt, cidr, err)
	}
	// alignment test
	if !ip.Equal(ipnet.IP) {
		return fmt.Errorf(cidrAlignErrFmt, cidr, ip, ipnet.String())
	}
	return nil
}

// syncMasqRules builds and applies the IPv4 masquerade rules from the current
// configuration. It is kept for backwards compatibility; the refresh loop uses
// applyMasqRules so IPv4 and IPv6 are always written from the same snapshot.
func (m *MasqDaemon) syncMasqRules() error {
	return m.applyMasqRules(m.iptables, false)
}

// syncMasqRulesIPv6 builds and applies the IPv6 masquerade rules from the
// current configuration when IPv6 is enabled. Kept for backwards compatibility;
// the refresh loop uses applyMasqRules.
func (m *MasqDaemon) syncMasqRulesIPv6() error {
	if !*enableIPv6 {
		return nil
	}
	return m.applyMasqRules(m.ip6tables, true)
}

// applyMasqRules builds the iptables-restore payload for one address family
// from m.config and applies it atomically. The RestoreAll call (and the chain
// re-creation line it begins with) is a single iptables-restore transaction, so
// a failed invocation leaves the kernel table at its previous state rather than
// half-written.
func (m *MasqDaemon) applyMasqRules(ipt utiliptables.Interface, ipv6 bool) error {
	if ipv6 && !*enableIPv6 {
		return nil
	}

	// make sure our custom chain for non-masquerade exists
	if _, err := ipt.EnsureChain(utiliptables.TableNAT, masqChain); err != nil {
		return err
	}

	// ensure that any non-local in POSTROUTING jumps to masqChain
	if err := m.ensurePostroutingJump(ipt, ipv6); err != nil {
		return err
	}

	lines := buildMasqRules(m.config, ipv6)
	return ipt.RestoreAll(lines.Bytes(), utiliptables.NoFlushTables, utiliptables.NoRestoreCounters)
}

// buildMasqRules renders the iptables-restore payload for one address family.
// IPv4 and IPv6 payloads for a refresh round are rendered from the same
// MasqConfig so the two families can never diverge across a refresh.
func buildMasqRules(config *MasqConfig, ipv6 bool) *bytes.Buffer {
	lines := bytes.NewBuffer(nil)
	writeLine(lines, "*nat")
	writeLine(lines, utiliptables.MakeChainLine(masqChain)) // effectively flushes masqChain atomically with rule restore

	if ipv6 {
		// link-local IPv6 CIDR is non-masquerade by default
		if !config.MasqLinkLocalIPv6 {
			writeNonMasqRule(lines, linkLocalCIDRIPv6)
		}
		for _, cidr := range config.NonMasqueradeCIDRs {
			if isIPv6CIDR(cidr) {
				writeNonMasqRule(lines, cidr)
			}
		}
	} else {
		// link-local CIDR is always non-masquerade
		if !config.MasqLinkLocal {
			writeNonMasqRule(lines, linkLocalCIDR)
		}
		// non-masquerade for user-provided CIDRs
		for _, cidr := range config.NonMasqueradeCIDRs {
			if !isIPv6CIDR(cidr) {
				writeNonMasqRule(lines, cidr)
			}
		}
	}

	// masquerade all other traffic that is not bound for a --dst-type LOCAL destination
	writeMasqRule(lines)
	writeLine(lines, "COMMIT")
	return lines
}

// NOTE(mtaufen): iptables requires names to be <= 28 characters, and somehow prepending "-m comment --comment " to this string makes it think this condition is violated
// Feel free to dig around in iptables and see if you can figure out exactly why; I haven't had time to fully trace how it parses and handle subcommands.
// If you want to investigate, get the source via `git clone git://git.netfilter.org/iptables.git`, `git checkout v1.4.21` (the version I've seen this issue on,
// though it may also happen on others), and start with `git grep XT_EXTENSION_MAXNAMELEN`.
const postRoutingMasqChainCommentFormat = `"ip-masq-agent: ensure nat POSTROUTING directs all non-LOCAL destination traffic to our custom %s chain"`

func postroutingJumpComment() string {
	return fmt.Sprintf(postRoutingMasqChainCommentFormat, masqChain)
}

func (m *MasqDaemon) ensurePostroutingJump(ipt utiliptables.Interface, ipv6 bool) error {
	_, err := ipt.EnsureRule(utiliptables.Append, utiliptables.TableNAT, utiliptables.ChainPostrouting,
		"-m", "comment", "--comment", postroutingJumpComment(),
		"-m", "addrtype", "!", "--dst-type", "LOCAL", "-j", string(masqChain))
	if err != nil {
		return fmt.Errorf("failed to ensure that %s chain %s jumps to MASQUERADE: %v%s", utiliptables.TableNAT, masqChain, err, ipv6Suffix(ipv6))
	}
	return nil
}

func ipv6Suffix(ipv6 bool) string {
	if ipv6 {
		return " for ipv6"
	}
	return ""
}

const nonMasqRuleComment = `-m comment --comment "ip-masq-agent: local traffic is not subject to MASQUERADE"`

func writeNonMasqRule(lines *bytes.Buffer, cidr string) {
	writeRule(lines, utiliptables.Append, masqChain, nonMasqRuleComment, "-d", cidr, "-j", "RETURN")
}

const masqRuleComment = `-m comment --comment "ip-masq-agent: outbound traffic is subject to MASQUERADE (must be last in chain)"`

func writeMasqRule(lines *bytes.Buffer) {
	writeRule(lines, utiliptables.Append, masqChain, masqRuleComment, "-j", "MASQUERADE")
}

// Similar syntax to utiliptables.Interface.EnsureRule, except you don't pass a table
// (you must write these rules under the line with the table name)
func writeRule(lines *bytes.Buffer, position utiliptables.RulePosition, chain utiliptables.Chain, args ...string) {
	fullArgs := append([]string{string(position), string(chain)}, args...)
	writeLine(lines, fullArgs...)
}

// Join all words with spaces, terminate with newline and write to buf.
func writeLine(lines *bytes.Buffer, words ...string) {
	lines.WriteString(strings.Join(words, " ") + "\n")
}

// isIPv6CIDR checks if the provided cidr block belongs to ipv6 family.
// If cidr belongs to ipv6 family, return true else it returns false
// which means the cidr belongs to ipv4 family
func isIPv6CIDR(cidr string) bool {
	ip, _, _ := net.ParseCIDR(cidr)
	return isIPv6(ip.String())
}

// isIPv6 checks if the provided ip belongs to ipv6 family.
// If ip belongs to ipv6 family, return true else it returns false
// which means the ip belongs to ipv4 family
func isIPv6(ip string) bool {
	return net.ParseIP(ip).To4() == nil
}
