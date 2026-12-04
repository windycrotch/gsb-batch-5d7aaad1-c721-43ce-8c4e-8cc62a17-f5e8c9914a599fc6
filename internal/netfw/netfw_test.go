package netfw

import (
	"net/netip"
	"strings"
	"testing"
)

// bbb-invoices as found on 2026-11-06.
func bbb() Inputs {
	return Inputs{
		Network: "gha-ci", NetworkExists: true, NetworkSubnet: "10.213.0.0/24", NetworkGateway: "10.213.0.1", NetworkBridge: "br-gha-ci",
		ResolvedConf: "nameserver 192.0.2.10\nnameserver 192.0.2.11\nnameserver 2001:db8::1:53\nsearch x.ts.net\n",
		ResolvConf:   "nameserver 127.0.0.53\n",
		HostAddrs:    []string{"198.51.100.10", "10.213.0.1", "100.64.1.2"},
	}
}

func TestDetectAdoptsExisting(t *testing.T) {
	h, err := Detect(bbb())
	if err != nil {
		t.Fatal(err)
	}
	if h.Subnet.String() != "10.213.0.0/24" || h.Gateway.String() != "10.213.0.1" || h.Bridge != "br-gha-ci" || !h.Exists {
		t.Fatalf("adopt: %+v", h)
	}
	if len(h.DNS) != 2 || h.DNS[0].String() != "192.0.2.10" {
		t.Fatalf("dns (IPv6 and stub skipped): %v", h.DNS)
	}
}

// Generated rules equal what setup-network.sh produced on bbb-invoices.
// Same allow rules as setup-network.sh; blocked traffic is REJECTed (fails
// fast) instead of DROPped (hung ~2 min per connect).
func TestRulesMatchLegacyScript(t *testing.T) {
	h, _ := Detect(bbb())
	fw, host, jumps := Rules(h, nil, TCP(5500))
	got := join(fw)
	want := strings.Join([]string{
		"-A RUNBOX -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN",
		"-A RUNBOX -d 192.0.2.10 -p udp --dport 53 -j RETURN",
		"-A RUNBOX -d 192.0.2.10 -p tcp --dport 53 -j RETURN",
		"-A RUNBOX -d 192.0.2.11 -p udp --dport 53 -j RETURN",
		"-A RUNBOX -d 192.0.2.11 -p tcp --dport 53 -j RETURN",
		"-A RUNBOX -d 10.0.0.0/8 -p tcp -j REJECT --reject-with tcp-reset", "-A RUNBOX -d 10.0.0.0/8 -j REJECT --reject-with icmp-admin-prohibited",
		"-A RUNBOX -d 172.16.0.0/12 -p tcp -j REJECT --reject-with tcp-reset", "-A RUNBOX -d 172.16.0.0/12 -j REJECT --reject-with icmp-admin-prohibited",
		"-A RUNBOX -d 192.168.0.0/16 -p tcp -j REJECT --reject-with tcp-reset", "-A RUNBOX -d 192.168.0.0/16 -j REJECT --reject-with icmp-admin-prohibited",
		"-A RUNBOX -d 100.64.0.0/10 -p tcp -j REJECT --reject-with tcp-reset", "-A RUNBOX -d 100.64.0.0/10 -j REJECT --reject-with icmp-admin-prohibited",
		"-A RUNBOX -d 169.254.0.0/16 -p tcp -j REJECT --reject-with tcp-reset", "-A RUNBOX -d 169.254.0.0/16 -j REJECT --reject-with icmp-admin-prohibited",
		"-A RUNBOX -d 127.0.0.0/8 -p tcp -j REJECT --reject-with tcp-reset", "-A RUNBOX -d 127.0.0.0/8 -j REJECT --reject-with icmp-admin-prohibited",
		"-A RUNBOX -d 224.0.0.0/4 -p tcp -j REJECT --reject-with tcp-reset", "-A RUNBOX -d 224.0.0.0/4 -j REJECT --reject-with icmp-admin-prohibited",
		"-A RUNBOX -d 0.0.0.0/8 -p tcp -j REJECT --reject-with tcp-reset", "-A RUNBOX -d 0.0.0.0/8 -j REJECT --reject-with icmp-admin-prohibited",
		"-A RUNBOX -j RETURN"}, "\n")
	if got != want {
		t.Fatalf("forward rules:\n%s\nwant:\n%s", got, want)
	}
	if join(host) != "-A RUNBOX-IN -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN\n-A RUNBOX-IN -d 10.213.0.1 -p tcp --dport 5500 -j RETURN\n-A RUNBOX-IN -p tcp -j REJECT --reject-with tcp-reset\n-A RUNBOX-IN -j REJECT --reject-with icmp-admin-prohibited" {
		t.Fatalf("host rules:\n%s", join(host))
	}
	if join(jumps) != "DOCKER-USER -i br-gha-ci -j RUNBOX\nINPUT -i br-gha-ci -j RUNBOX-IN" {
		t.Fatalf("jumps: %s", join(jumps))
	}
}

func TestAllowRulesBeforeDrops(t *testing.T) {
	h, _ := Detect(bbb())
	al, err := ParseAllowList([]string{"10.20.0.15:5443", "10.30.0.0/24", "192.168.1.5:53/udp", "100.64.1.2:22"}, h.Subnet)
	if err != nil {
		t.Fatal(err)
	}
	fw, host, _ := Rules(h, al, nil)
	s := join(fw)
	for _, w := range []string{"-d 10.20.0.15/32 -p tcp --dport 5443 -j RETURN", "-d 10.30.0.0/24 -j RETURN", "-d 192.168.1.5/32 -p udp --dport 53 -j RETURN"} {
		if !strings.Contains(s, w) {
			t.Errorf("missing %q", w)
		}
		if strings.Index(s, w) > strings.Index(s, "-j REJECT") {
			t.Errorf("%q after the drops", w)
		}
	}
	// a host address in allow opens the host path too
	if !strings.Contains(join(host), "-d 100.64.1.2/32 -p tcp --dport 22 -j RETURN") {
		t.Errorf("host-path allow missing:\n%s", join(host))
	}
	if strings.Contains(join(host), "10.30.0.0") {
		t.Error("non-host allow leaked into host path")
	}
}

func TestParseAllow(t *testing.T) {
	ok := map[string]string{"10.20.0.15:5443": "10.20.0.15:5443", "10.30.0.0/24": "10.30.0.0/24", "10.30.0.7/24": "10.30.0.0/24",
		"192.168.1.5:53/udp": "192.168.1.5:53/udp", "172.16.0.1:80/tcp": "172.16.0.1:80", "8.8.8.8": "8.8.8.8"}
	for in, want := range ok {
		a, err := ParseAllow(in)
		if err != nil || a.String() != want {
			t.Errorf("%s -> %v %v", in, a, err)
		}
	}
	for _, bad := range []string{"", "0.0.0.0/0", "0.0.0.0/0:443", "db.internal:5432", "10.0.0.1:", "10.0.0.1:0", "10.0.0.1:70000",
		"10.0.0.1:22/sctp", "fd00::1", "10.0.0.1/33"} {
		if _, err := ParseAllow(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := ParseAllowList([]string{"10.213.0.0/16"}, netip.MustParsePrefix("10.213.0.0/24")); err == nil {
		t.Error("entry covering the runner subnet accepted")
	}
	if _, err := ParseAllowList([]string{"10.213.0.5"}, netip.MustParsePrefix("10.213.0.0/24")); err == nil {
		t.Error("runner inside subnet accepted")
	}
}

func TestDetectNewNetworkPicksFreeSubnet(t *testing.T) {
	in := Inputs{Network: "gha-ci", ResolvConf: "nameserver 1.1.1.1\n",
		UsedPrefixes: []string{"0.0.0.0/0", "10.213.0.0/24", "10.213.1.0/24", "10.0.0.0/16"}}
	h, err := Detect(in)
	if err != nil {
		t.Fatal(err)
	}
	if h.Subnet.String() != "10.213.2.0/24" || h.Gateway.String() != "10.213.2.1" || h.Bridge != "br-gha-ci" || h.Exists {
		t.Fatalf("new: %+v", h)
	}
	if len(h.DNS) != 1 || h.DNS[0].String() != "1.1.1.1" {
		t.Fatalf("dns from /etc/resolv.conf: %v", h.DNS)
	}
	in.UsedPrefixes = []string{"10.213.0.0/16"}
	if _, err := Detect(in); err == nil || !strings.Contains(err.Error(), "no free /24") {
		t.Fatalf("no free /24: %v", err)
	}
	if bridgeName("a-very-long-network-name") != "br-a-very-long-" {
		t.Error("bridge name not capped at 15")
	}
}

func TestDetectFailures(t *testing.T) {
	in := bbb()
	in.ResolvedConf, in.ResolvConf = "", "nameserver 127.0.0.53\n"
	if _, err := Detect(in); err == nil || !strings.Contains(err.Error(), "DNS") {
		t.Fatalf("no dns: %v", err)
	}
	in = bbb()
	in.DockerDaemonDNS = []string{"9.9.9.9"}
	in.ResolvedConf, in.ResolvConf = "", ""
	if h, err := Detect(in); err != nil || h.DNS[0].String() != "9.9.9.9" {
		t.Fatalf("daemon dns fallback: %v %v", h.DNS, err)
	}
	in = bbb()
	in.NetworkIPv6 = true
	if _, err := Detect(in); err == nil || !strings.Contains(err.Error(), "IPv6") {
		t.Fatalf("ipv6: %v", err)
	}
	in = bbb()
	in.NetworkBridge = ""
	if _, err := Detect(in); err == nil || !strings.Contains(err.Error(), "bridge") {
		t.Fatalf("no bridge: %v", err)
	}
}

func TestSummary(t *testing.T) {
	h, _ := Detect(bbb())
	al, _ := ParseAllowList([]string{"10.20.0.15:5443"}, h.Subnet)
	s := Summary(h, al, TCP(5500))
	if s != "network gha-ci (adopted) subnet=10.213.0.0/24 gateway=10.213.0.1 bridge=br-gha-ci dns=192.0.2.10,192.0.2.11 hostPorts=5500 allow=10.20.0.15:5443" {
		t.Fatal(s)
	}
}

func join(rs []Rule) string {
	l := make([]string, len(rs))
	for i, r := range rs {
		l[i] = strings.Join(r, " ")
	}
	return strings.Join(l, "\n")
}

func TestNothingIsSilentlyDropped(t *testing.T) {
	h, _ := Detect(bbb())
	fw, host, _ := Rules(h, nil, TCP(5500))
	for _, r := range append(fw, host...) {
		if strings.Contains(strings.Join(r, " "), "-j DROP") {
			t.Fatalf("DROP makes blocked connections hang: %v", r)
		}
	}
}

// rfc GHA-018: the DNS forwarder needs 53 over udp and tcp on the bridge IP.
func TestUDPHostPorts(t *testing.T) {
	h, _ := Detect(bbb())
	ports := append(TCP(5500, 53), HostPort{Port: 53, Proto: "udp"})
	_, host, _ := Rules(h, nil, ports)
	want := "-A RUNBOX-IN -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN\n" +
		"-A RUNBOX-IN -d 10.213.0.1 -p tcp --dport 53 -j RETURN\n" +
		"-A RUNBOX-IN -d 10.213.0.1 -p udp --dport 53 -j RETURN\n" +
		"-A RUNBOX-IN -d 10.213.0.1 -p tcp --dport 5500 -j RETURN\n" +
		"-A RUNBOX-IN -p tcp -j REJECT --reject-with tcp-reset\n-A RUNBOX-IN -j REJECT --reject-with icmp-admin-prohibited"
	if join(host) != want {
		t.Fatalf("host rules:\n%s", join(host))
	}
	if s := Summary(h, nil, ports); !strings.Contains(s, "hostPorts=53,53/udp,5500") {
		t.Fatal(s)
	}
}
