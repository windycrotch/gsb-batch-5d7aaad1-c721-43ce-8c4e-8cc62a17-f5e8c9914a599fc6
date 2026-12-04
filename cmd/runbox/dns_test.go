package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/dnsfwd"
	"github.com/bigbadbyte/runbox/internal/metrics"
	"github.com/bigbadbyte/runbox/internal/netfw"
	"github.com/bigbadbyte/runbox/internal/testutil"
)

func dnsRes(profiles ...config.Profile) *config.Resolved {
	res := &config.Resolved{Profiles: profiles}
	res.DNS = config.DNSConfig{Enabled: true, Listen: "10.213.0.1:53", Control: "/run/gha-dns/control.sock",
		Upstreams: []string{"host"}, Timeout: config.Duration{Duration: time.Second}, Attempts: 3,
		CheckInterval: config.Duration{Duration: time.Minute}}
	return res
}

func fwdProfile(id string, fallback bool, aaaa string) config.Profile {
	p := testProfile(id, id+"-ci")
	p.Config.Run.DNS = config.RunnerDNS{Use: "forwarder", Fallback: fallback, AAAA: aaaa}
	return p
}

// rfc GHA-018: runners get the forwarder first, then (fallback) the host's
// upstreams; use: host leaves Docker's default.
func TestRunnerDNS(t *testing.T) {
	host := []netip.Addr{netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("192.0.2.11")}
	d := dnsRes().DNS
	if got := runnerDNS(fwdProfile("a", true, "onlyIfNoA"), d, host); strings.Join(got, ",") != "10.213.0.1,192.0.2.10,192.0.2.11" {
		t.Fatalf("fallback: %v", got)
	}
	if got := runnerDNS(fwdProfile("a", false, "onlyIfNoA"), d, host); strings.Join(got, ",") != "10.213.0.1" {
		t.Fatalf("no fallback: %v", got)
	}
	p := fwdProfile("a", true, "pass")
	p.Config.Run.DNS.Use = "host"
	if got := runnerDNS(p, d, host); got != nil {
		t.Fatalf("use: host: %v", got)
	}
	d.Enabled = false
	if got := runnerDNS(fwdProfile("a", true, "pass"), d, host); got != nil {
		t.Fatalf("forwarder off: %v", got)
	}
}

func TestRunnerSpecCarriesDNS(t *testing.T) {
	p := fwdProfile("acme", true, "onlyIfNoA")
	d := &daemon{log: discard(), res: dnsRes(p)}
	d.hostDNS = []netip.Addr{netip.MustParseAddr("192.0.2.10")}
	s, err := d.runnerSpec(p, discard())
	if err != nil || strings.Join(s.DNS, ",") != "10.213.0.1,192.0.2.10" {
		t.Fatalf("spec dns %v %v", s.DNS, err)
	}
}

// fakeDNSCtl records forwarder registrations.
type fakeDNSCtl struct {
	mu    sync.Mutex
	reg   map[netip.Addr]dnsfwd.Client
	syncs int
	err   error
}

func (f *fakeDNSCtl) Register(_ context.Context, ip netip.Addr, c dnsfwd.Client) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reg[ip] = c
	return f.err
}

func (f *fakeDNSCtl) Unregister(_ context.Context, ip netip.Addr) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.reg, ip)
	return f.err
}

func (f *fakeDNSCtl) Sync(_ context.Context, all map[netip.Addr]dnsfwd.Client) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncs++
	f.reg = map[netip.Addr]dnsfwd.Client{}
	for k, v := range all {
		f.reg[k] = v
	}
	return f.err
}

// A started runner is registered with its profile's AAAA policy and metrics
// identity, unregistered when gone, and kept by the periodic sync.
func TestDNSLinkRegistersRunners(t *testing.T) {
	t.Setenv("STATE_DIRECTORY", t.TempDir())
	root := fwdProfile(config.DefaultProfile, true, "strip")
	gloss := testProfile("gloss", "gloss-ci")
	gloss.Config.Run.DNS = config.RunnerDNS{Use: "host", AAAA: "onlyIfNoA"}
	res := dnsRes(root, gloss)
	ctl := &fakeDNSCtl{reg: map[netip.Addr]dnsfwd.Client{}}
	ip := netip.MustParseAddr("10.213.0.9")
	lookup := func(_ context.Context, id, network string) (netip.Addr, error) {
		if network != "gha-ci" {
			return netip.Addr{}, errors.New("wrong network " + network)
		}
		return ip, nil
	}
	l := newDNSLink(res, ctl, lookup, discard())
	if l == nil || l.observer(gloss) != nil {
		t.Fatal("link for forwarder users only")
	}
	d := &daemon{log: discard(), res: res}
	d.dns = l
	rt := testutil.NewFake()
	sc := startOne(t, d, rt, root, nil, 1)
	ctl.mu.Lock()
	got := ctl.reg[ip]
	ctl.mu.Unlock()
	if got != (dnsfwd.Client{Profile: "root", ScaleSet: root.Config.Name, Driver: "testfake", AAAA: "strip"}) {
		t.Fatalf("registered %+v", got)
	}
	if err := l.syncOnce(context.Background()); err != nil || len(ctl.reg) != 1 {
		t.Fatalf("sync %v %v", err, ctl.reg)
	}
	sc.Shutdown(context.Background(), true)
	if len(ctl.reg) != 0 {
		t.Fatalf("removed runner still registered: %v", ctl.reg)
	}
	if newDNSLink(dnsRes(gloss), ctl, lookup, discard()) != nil {
		t.Fatal("no runner config uses the forwarder: no link")
	}
	var nilLink *dnsLink
	nilLink.syncLoop(context.Background())
	if nilLink.observer(root) != nil {
		t.Fatal("nil link: no observer")
	}
}

func TestDNSHostPortsAndEndpointCheck(t *testing.T) {
	res := dnsRes(fwdProfile("a", true, "onlyIfNoA"))
	ports := hostPorts(res, "10.213.0.1")
	if len(ports) != 2 || ports[0] != (netfw.HostPort{Port: 53, Proto: "tcp"}) || ports[1].Proto != "udp" {
		t.Fatalf("ports %v", ports)
	}
	h := netfw.Host{Network: "gha-ci", Subnet: netip.MustParsePrefix("10.213.5.0/24"), Gateway: netip.MustParseAddr("10.213.5.1")}
	if err := checkRunnerEndpoints(res, h, nil); err == nil || !strings.Contains(err.Error(), "dns.listen") {
		t.Fatalf("listen on another subnet must be refused: %v", err)
	}
	if len(hostPorts(res, "10.213.5.1")) != 0 {
		t.Fatal("listen not on the bridge IP opens nothing")
	}
	res.Profiles[0].Config.Run.DNS.Use = "host"
	if len(hostPorts(res, "10.213.0.1")) != 0 || checkRunnerEndpoints(res, h, nil) != nil {
		t.Fatal("nobody uses the forwarder: no port, no check")
	}
}

// The drift check reports a rewritten chain (rfc GHA-015/GHA-018).
func TestFirewallCheckLoop(t *testing.T) {
	res := dnsRes(fwdProfile("a", true, "onlyIfNoA"))
	rec := metrics.New("t")
	log, buf := bufLogger()
	d := &daemon{log: log, res: res, rec: rec}
	installed := "-A RUNBOX-IN -d 10.213.0.1/32 -p tcp -m tcp --dport 53 -j RETURN\n-A RUNBOX-IN -d 10.213.0.1/32 -p udp -m udp --dport 53 -j RETURN\n"
	var mu sync.Mutex
	run := func(args ...string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		return installed, nil
	}
	res.DNS.CheckInterval.Duration = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.firewallCheckLoop(ctx, run); close(done) }()
	waitFor(t, func() bool { return strings.Contains(scrape(t, rec), "runbox_dns_firewall_ok 1") })
	mu.Lock()
	installed = "-A RUNBOX-IN -d 10.213.0.1/32 -p tcp -m tcp --dport 5500 -j RETURN\n"
	mu.Unlock()
	waitFor(t, func() bool { return strings.Contains(scrape(t, rec), "runbox_dns_firewall_ok 0") })
	waitFor(t, func() bool { return strings.Contains(buf.String(), "no longer lets runners reach the DNS forwarder") })
	cancel()
	<-done
	if strings.Count(buf.String(), "no longer lets runners") != 1 {
		t.Fatalf("warn once per change:\n%s", buf.String())
	}
	// unprivileged (iptables not readable): the check turns itself off,
	// never reports the rule missing
	rec2 := metrics.New("t")
	log2, buf2 := bufLogger()
	d2 := &daemon{log: log2, res: res, rec: rec2}
	d2.firewallCheckLoop(context.Background(), func(...string) (string, error) { return "", errors.New("Permission denied (you must be root)") })
	if !strings.Contains(buf2.String(), "firewall check off") || strings.Contains(scrape(t, rec2), "runbox_dns_firewall_ok 0") {
		t.Fatalf("unreadable firewall: %s", buf2.String())
	}
}

// End to end on loopback: the forwarder service answers, -check's probe
// passes, the control socket works, dns-config prints values.
func TestServeDNSAndProbe(t *testing.T) {
	up := fakeUpstream(t)
	old := hostDNSOf
	hostDNSOf = func() []netip.Addr { return nil }
	t.Cleanup(func() { hostDNSOf = old })
	port := freeUDPPort(t)
	res := dnsRes(fwdProfile(config.DefaultProfile, true, "onlyIfNoA"))
	res.DNS.Listen = "127.0.0.1:" + port
	res.DNS.Control = filepath.Join(t.TempDir(), "dns.sock")
	upstreamOverride = dnsfwd.FixedServers(up)
	t.Cleanup(func() { upstreamOverride = nil })
	res.DNS.Cache = config.DNSCacheConfig{MaxEntries: 100, MaxTTL: config.Duration{Duration: time.Hour}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveDNS(ctx, res, discard()) }()
	var perr error
	for i := 0; i < 100; i++ {
		if perr = probeDNS(context.Background(), res); perr == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if perr != nil {
		t.Fatalf("probe: %v", perr)
	}
	s, err := dnsfwd.NewControlClient(res.DNS.Control).Stats(context.Background())
	if err != nil || !s.Up || len(s.Profiles) != 1 || s.Profiles[0].Profile != "root" {
		t.Fatalf("stats %+v %v", s, err)
	}
	for k, want := range map[string]string{"dns.enabled": "true", "dns.listen": res.DNS.Listen, "dns.port": port, "dns.control": res.DNS.Control} {
		if v, err := dnsValue(res, k); err != nil || v != want {
			t.Errorf("%s = %q %v", k, v, err)
		}
	}
	if _, err := dnsValue(res, "dns.nope"); err == nil {
		t.Error("unknown key")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	res.DNS.Enabled = false
	if serveDNS(context.Background(), res, discard()) == nil {
		t.Fatal("disabled: error")
	}
}

func freeUDPPort(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	l, err := net.Listen("tcp4", pc.LocalAddr().String())
	if err != nil {
		t.Skip("port not free for tcp too")
	}
	l.Close()
	_, p, _ := net.SplitHostPort(pc.LocalAddr().String())
	return p
}

// fakeUpstream answers A github.com. with 192.0.2.1 on loopback UDP.
func fakeUpstream(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if out := answerA(buf[:n]); out != nil {
				_, _ = pc.WriteTo(out, addr)
			}
		}
	}()
	return pc.LocalAddr().String()
}
