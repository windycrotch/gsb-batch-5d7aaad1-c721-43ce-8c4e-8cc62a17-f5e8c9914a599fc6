// Package netfw sets up the runner network and its firewall (rfc GHA-009):
// everything is detected from the host; the only setting is network.allow.
//
// Policy (same as the former deploy/setup-network.sh):
//   - forward path (chain RUNBOX from DOCKER-USER, -i <bridge>): established
//     traffic, then the detected upstream DNS servers (53/udp+tcp), then each
//     network.allow entry, then REJECT every private/special range; the rest
//     (the internet) passes.
//   - host path (chain RUNBOX-IN from INPUT, -i <bridge>): established, the
//     host ports on the bridge gateway IP (registry cache tcp, DNS forwarder
//     udp+tcp), network.allow entries that are host addresses, then REJECT.
//
// REJECT (tcp-reset / icmp-admin-prohibited), never DROP: blocked
// connections fail immediately instead of hanging in connect timeouts.
//
// IPv4 only; a runner network with IPv6 enabled is refused.
package netfw

import (
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"
)

// Chains used. Variables only so scratch tests can use their own chains
// (RUNBOX_FW_CHAIN_PREFIX, see cmd/runbox). legacyChains: the chains of
// 0.2x (and deploy/setup-network.sh); Apply removes them and their jumps
// once the new chains are in, so no stale rule keeps filtering (rfc
// RBX-001). A daemon of 0.2x sharing the runner network would put them
// back: run the same major on one network.
var (
	ChainForward = "RUNBOX"
	ChainHost    = "RUNBOX-IN"
	legacyChains = []string{"GHA-CI", "GHA-CI-IN"}
)

// SetChainPrefix renames the chains to <prefix> and <prefix>-IN (and
// leaves any other chains alone: scratch tests run next to a live daemon).
func SetChainPrefix(p string) {
	if p != "" {
		ChainForward, ChainHost = p, p+"-IN"
		legacyChains = nil
	}
}

// Blocked are the private/special IPv4 ranges runners may not reach.
var Blocked = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10",
	"169.254.0.0/16", "127.0.0.0/8", "224.0.0.0/4", "0.0.0.0/8"}

// Allow is one network.allow entry: <ip|cidr>[:<port>[/tcp|/udp]].
type Allow struct {
	Prefix netip.Prefix
	Port   int    // 0 = all ports
	Proto  string // "tcp" | "udp" | "" (all, only when Port == 0)
}

func (a Allow) String() string {
	s := a.Prefix.String()
	if a.Prefix.IsSingleIP() {
		s = a.Prefix.Addr().String()
	}
	if a.Port > 0 {
		s += ":" + strconv.Itoa(a.Port)
		if a.Proto == "udp" {
			s += "/udp"
		}
	}
	return s
}

// ParseAllow parses one entry.
func ParseAllow(s string) (Allow, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Allow{}, errors.New("empty entry")
	}
	addr, port := s, ""
	if i := strings.LastIndex(s, ":"); i >= 0 {
		addr, port = s[:i], s[i+1:]
		if port == "" {
			return Allow{}, fmt.Errorf("%q: empty port", s)
		}
	}
	var a Allow
	var err error
	if a.Prefix, err = parseAllowAddr(s, addr); err != nil {
		return Allow{}, err
	}
	if port != "" {
		if a.Port, a.Proto, err = parseAllowPort(s, port); err != nil {
			return Allow{}, err
		}
	}
	return a, nil
}

// parseAllowAddr parses the address part (IPv4 address or CIDR) of entry s.
// A prefix covering everything (/0) is refused.
func parseAllowAddr(s, addr string) (netip.Prefix, error) {
	var pfx netip.Prefix
	if strings.Contains(addr, "/") {
		p, err := netip.ParsePrefix(addr)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("%q: not an IPv4 address or CIDR (hostnames are not accepted)", s)
		}
		pfx = p.Masked()
	} else {
		ip, err := netip.ParseAddr(addr)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("%q: not an IPv4 address or CIDR (hostnames are not accepted)", s)
		}
		pfx = netip.PrefixFrom(ip, ip.BitLen())
	}
	if !pfx.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("%q: only IPv4 is supported", s)
	}
	if pfx.Bits() == 0 {
		return netip.Prefix{}, fmt.Errorf("%q: allowing everything defeats the firewall", s)
	}
	return pfx, nil
}

// parseAllowPort parses "<port>[/tcp|/udp]" of entry s; the protocol
// defaults to tcp.
func parseAllowPort(s, port string) (int, string, error) {
	p, proto, _ := strings.Cut(port, "/")
	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 {
		return 0, "", fmt.Errorf("%q: bad port", s)
	}
	switch proto {
	case "", "tcp":
		proto = "tcp"
	case "udp":
	default:
		return 0, "", fmt.Errorf("%q: protocol must be tcp or udp", s)
	}
	return n, proto, nil
}

// ParseAllowList parses entries and rejects ones covering the runner subnet
// (if known; pass an invalid prefix to skip that check).
func ParseAllowList(entries []string, subnet netip.Prefix) ([]Allow, error) {
	var out []Allow
	var errs []error
	for _, e := range entries {
		a, err := ParseAllow(e)
		if err != nil {
			errs = append(errs, fmt.Errorf("network.allow: %w", err))
			continue
		}
		if subnet.IsValid() && a.Prefix.Overlaps(subnet) {
			errs = append(errs, fmt.Errorf("network.allow: %s overlaps the runner subnet %s (runners would reach each other)", e, subnet))
			continue
		}
		out = append(out, a)
	}
	return out, errors.Join(errs...)
}

// Host describes what was detected (or what to create).
type Host struct {
	Network  string       // docker network name
	Exists   bool         // the network already exists
	Subnet   netip.Prefix // IPv4 subnet
	Gateway  netip.Addr   // bridge IP on the host
	Bridge   string       // bridge interface
	IPv6     bool         // network has IPv6 enabled (refused)
	DNS      []netip.Addr // upstream DNS servers (IPv4)
	HostAddr []netip.Addr // addresses of the host itself (for allow on the host path)
}

// Inputs are the raw facts detection works from (gathered by Gather on a
// real host, faked in tests).
type Inputs struct {
	Network         string
	NetworkExists   bool
	NetworkSubnet   string // IPAM of the existing network
	NetworkGateway  string
	NetworkBridge   string
	NetworkIPv6     bool
	UsedPrefixes    []string // routes + subnets of all docker networks
	ResolvedConf    string   // /run/systemd/resolve/resolv.conf ("" if absent)
	ResolvConf      string   // /etc/resolv.conf
	DockerDaemonDNS []string // daemon.json "dns"
	HostAddrs       []string
}

// Pool new runner subnets are taken from.
var Pool = netip.MustParsePrefix("10.213.0.0/16")

// Detect turns inputs into a Host or an error naming what's missing.
func Detect(in Inputs) (Host, error) {
	h := Host{Network: in.Network, Exists: in.NetworkExists, Bridge: in.NetworkBridge, IPv6: in.NetworkIPv6}
	if h.Network == "" {
		return h, errors.New("runner.network is empty")
	}
	var err error
	if in.NetworkExists {
		err = adoptNetwork(&h, in)
	} else {
		err = planNetwork(&h, in.UsedPrefixes)
	}
	if err != nil {
		return h, err
	}
	h.DNS = detectDNS(in)
	if len(h.DNS) == 0 {
		return h, errors.New("cannot detect upstream DNS servers (no non-loopback nameserver in /run/systemd/resolve/resolv.conf, /etc/resolv.conf or the Docker daemon's \"dns\"); runners would have no name resolution")
	}
	for _, a := range in.HostAddrs {
		if ip, err := netip.ParseAddr(a); err == nil && ip.Is4() {
			h.HostAddr = append(h.HostAddr, ip)
		}
	}
	return h, nil
}

// adoptNetwork fills h's subnet and gateway from the existing network and
// refuses one without an IPv4 subnet or bridge, or with IPv6 enabled.
func adoptNetwork(h *Host, in Inputs) error {
	p, err := netip.ParsePrefix(in.NetworkSubnet)
	if err != nil || !p.Addr().Is4() {
		return fmt.Errorf("docker network %s: cannot detect its IPv4 subnet (%q)", h.Network, in.NetworkSubnet)
	}
	h.Subnet = p.Masked()
	if g, err := netip.ParseAddr(in.NetworkGateway); err == nil {
		h.Gateway = g
	} else {
		h.Gateway = h.Subnet.Addr().Next()
	}
	if h.Bridge == "" {
		return fmt.Errorf("docker network %s: cannot detect its bridge interface (not a bridge network?)", h.Network)
	}
	if h.IPv6 {
		return fmt.Errorf("docker network %s has IPv6 enabled; the firewall is IPv4 only", h.Network)
	}
	return nil
}

// planNetwork picks a free subnet, gateway and bridge name for a network
// still to be created.
func planNetwork(h *Host, used []string) error {
	p, err := freeSubnet(used)
	if err != nil {
		return err
	}
	h.Subnet = p
	h.Gateway = p.Addr().Next()
	h.Bridge = bridgeName(h.Network)
	return nil
}

// bridgeName is "br-<network>" capped at the 15-byte interface name limit.
func bridgeName(network string) string {
	n := "br-" + network
	if len(n) > 15 {
		n = n[:15]
	}
	return n
}

func freeSubnet(used []string) (netip.Prefix, error) {
	var ps []netip.Prefix
	for _, u := range used {
		if p, err := netip.ParsePrefix(u); err == nil && p.Addr().Is4() {
			ps = append(ps, p.Masked())
		}
	}
	base := Pool.Addr().As4()
	for i := 0; i < 256; i++ {
		c := netip.PrefixFrom(netip.AddrFrom4([4]byte{base[0], base[1], byte(i), 0}), 24)
		free := true
		for _, p := range ps {
			if p.Bits() > 0 && p.Overlaps(c) { // default route (0/0) doesn't count
				free = false
				break
			}
		}
		if free {
			return c, nil
		}
	}
	return netip.Prefix{}, fmt.Errorf("no free /24 in %s for the runner network (all used by routes or docker networks)", Pool)
}

func nameservers(conf string) []netip.Addr {
	var out []netip.Addr
	for _, l := range strings.Split(conf, "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 && f[0] == "nameserver" {
			if ip, err := netip.ParseAddr(f[1]); err == nil && ip.Is4() && !ip.IsLoopback() {
				out = append(out, ip)
			}
		}
	}
	return out
}

// HostDNS returns the host's upstream DNS servers from its resolver files
// (systemd-resolved's uplinks, else /etc/resolv.conf without loopback
// stubs, else Docker's "dns"): IPv4 only. The DNS forwarder's "host"
// upstream uses the same rule as the firewall (rfc GHA-018).
func HostDNS(resolvedConf, resolvConf string, dockerDNS []string) []netip.Addr {
	return detectDNS(Inputs{ResolvedConf: resolvedConf, ResolvConf: resolvConf, DockerDaemonDNS: dockerDNS})
}

func detectDNS(in Inputs) []netip.Addr {
	if d := nameservers(in.ResolvedConf); len(d) > 0 {
		return d
	}
	if d := nameservers(in.ResolvConf); len(d) > 0 {
		return d
	}
	var out []netip.Addr
	for _, s := range in.DockerDaemonDNS {
		if ip, err := netip.ParseAddr(s); err == nil && ip.Is4() && !ip.IsLoopback() {
			out = append(out, ip)
		}
	}
	return out
}

// Rule is one iptables invocation (args after "iptables").
type Rule []string

// HostPort is a port on the bridge gateway IP runners may reach: the
// registry cache (tcp), the DNS forwarder (udp and tcp, rfc GHA-018).
type HostPort struct {
	Port  int
	Proto string // "tcp" | "udp"
}

// TCP returns tcp host ports for ports.
func TCP(ports ...int) []HostPort {
	out := make([]HostPort, len(ports))
	for i, p := range ports {
		out[i] = HostPort{Port: p, Proto: "tcp"}
	}
	return out
}

func (p HostPort) String() string {
	if p.Proto == "udp" {
		return strconv.Itoa(p.Port) + "/udp"
	}
	return strconv.Itoa(p.Port)
}

// sortHostPorts orders by port, tcp before udp (stable rule order).
func sortHostPorts(in []HostPort) []HostPort {
	out := append([]HostPort{}, in...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Port != out[j].Port {
			return out[i].Port < out[j].Port
		}
		return out[i].Proto < out[j].Proto
	})
	return out
}

// HostPortRule is the RUNBOX-IN rule opening p on gw (also used by the
// drift check).
func HostPortRule(gw netip.Addr, p HostPort) Rule {
	return Rule{"-A", ChainHost, "-d", gw.String(), "-p", p.Proto, "--dport", strconv.Itoa(p.Port), "-j", "RETURN"}
}

// Rules generates the chain contents (flush + rules) and the jump rules.
// hostPorts are ports on the gateway IP runners may reach.
func Rules(h Host, allow []Allow, hostPorts []HostPort) (forward, host []Rule, jumps []Rule) {
	fw := func(args ...string) { forward = append(forward, append(Rule{"-A", ChainForward}, args...)) }
	fw("-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "RETURN")
	for _, d := range h.DNS {
		fw("-d", d.String(), "-p", "udp", "--dport", "53", "-j", "RETURN")
		fw("-d", d.String(), "-p", "tcp", "--dport", "53", "-j", "RETURN")
	}
	for _, a := range allow {
		fw(allowArgs(a)...)
	}
	// REJECT, not DROP: a blocked connection must fail at once. With DROP a
	// job (or dockerd retrying a mirror/login) hangs ~2 min per attempt in
	// TCP connect timeouts, which looks like a slow runner. Same protection:
	// nothing gets through either way. TCP gets a reset, the rest ICMP.
	for _, b := range Blocked {
		fw("-d", b, "-p", "tcp", "-j", "REJECT", "--reject-with", "tcp-reset")
		fw("-d", b, "-j", "REJECT", "--reject-with", "icmp-admin-prohibited")
	}
	fw("-j", "RETURN")

	hs := func(args ...string) { host = append(host, append(Rule{"-A", ChainHost}, args...)) }
	hs("-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "RETURN")
	for _, p := range sortHostPorts(hostPorts) {
		host = append(host, HostPortRule(h.Gateway, p))
	}
	for _, a := range allow {
		for _, ip := range h.HostAddr {
			if a.Prefix.Contains(ip) {
				hs(allowArgsTo(a, ip.String()+"/32")...)
			}
		}
	}
	hs("-p", "tcp", "-j", "REJECT", "--reject-with", "tcp-reset")
	hs("-j", "REJECT", "--reject-with", "icmp-admin-prohibited")

	jumps = []Rule{
		{"DOCKER-USER", "-i", h.Bridge, "-j", ChainForward},
		{"INPUT", "-i", h.Bridge, "-j", ChainHost},
	}
	return forward, host, jumps
}

func allowArgs(a Allow) []string { return allowArgsTo(a, a.Prefix.String()) }

func allowArgsTo(a Allow, dst string) []string {
	args := []string{"-d", dst}
	if a.Port > 0 {
		args = append(args, "-p", a.Proto, "--dport", strconv.Itoa(a.Port))
	}
	return append(args, "-j", "RETURN")
}

// Summary is the one log line describing the setup.
func Summary(h Host, allow []Allow, hostPorts []HostPort) string {
	dns := make([]string, len(h.DNS))
	for i, d := range h.DNS {
		dns[i] = d.String()
	}
	al := make([]string, len(allow))
	for i, a := range allow {
		al[i] = a.String()
	}
	sorted := sortHostPorts(hostPorts)
	ps := make([]string, len(sorted))
	for i, p := range sorted {
		ps[i] = p.String()
	}
	state := "adopted"
	if !h.Exists {
		state = "created"
	}
	return fmt.Sprintf("network %s (%s) subnet=%s gateway=%s bridge=%s dns=%s hostPorts=%s allow=%s",
		h.Network, state, h.Subnet, h.Gateway, h.Bridge, orNone(dns), orNone(ps), orNone(al))
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ",")
}
