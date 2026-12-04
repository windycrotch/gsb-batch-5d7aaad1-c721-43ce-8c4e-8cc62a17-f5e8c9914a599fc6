package main

import (
	"context"
	"errors"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/dnsfwd"
	"github.com/bigbadbyte/runbox/internal/netfw"
	"github.com/bigbadbyte/runbox/internal/rebind"
)

// fakeNet answers GatherNetwork with a runner network on subnet.
type fakeNet struct {
	in  netfw.Inputs
	err error
}

func (f fakeNet) GatherNetwork(context.Context, string) (netfw.Inputs, error) { return f.in, f.err }

func netOn(subnet, gw string) fakeNet {
	return fakeNet{in: netfw.Inputs{Network: "gha-ci", NetworkExists: true, NetworkSubnet: subnet, NetworkGateway: gw,
		NetworkBridge: "br-gha-ci", ResolvedConf: "nameserver 192.0.2.10\n"}}
}

// rfc GHA-020: auto listen follows the runner network, wherever it is.
func TestDetectGatewayResolvesAuto(t *testing.T) {
	res := dnsRes(fwdProfile("a", true, "onlyIfNoA"))
	res.DNS.Listen = "auto"
	res.RegistryCache = config.RegistryCacheConfig{Enabled: true, Listen: "auto:15500", Control: "/run/c.sock"}
	d := &daemon{res: res, log: discard()}
	if err := d.detectGateway(context.Background(), netOn("10.213.3.0/24", "10.213.3.1")); err != nil {
		t.Fatal(err)
	}
	if res.DNS.Listen != "10.213.3.1:53" || res.RegistryCache.Listen != "10.213.3.1:15500" || d.gwy.subnet.String() != "10.213.3.0/24" {
		t.Fatalf("%s %s %v", res.DNS.Listen, res.RegistryCache.Listen, d.gwy)
	}
	tg := d.listenTargets()
	if tg[res.DNS.Control] != (rebind.Listen{Addr: "10.213.3.1:53", Subnet: "10.213.3.0/24"}) || tg["/run/c.sock"].Addr != "10.213.3.1:15500" {
		t.Fatalf("targets %v", tg)
	}
	// the firewall and endpoint check use the resolved address
	if p := hostPorts(res, "10.213.3.1"); len(p) != 3 {
		t.Fatalf("ports %v", p)
	}
	for _, f := range []fakeNet{{err: errors.New("docker down")}, {in: netfw.Inputs{Network: "gha-ci"}}} {
		if err := (&daemon{res: dnsRes(fwdProfile("a", true, "onlyIfNoA")), log: discard()}).detectGateway(context.Background(), f); err == nil {
			t.Fatalf("%+v: want an error", f)
		}
	}
	if err := (&daemon{res: &config.Resolved{}, log: discard()}).detectGateway(context.Background(), fakeNet{}); err != nil {
		t.Fatal("no profiles: nothing to detect")
	}
}

// End to end on loopback: the DNS forwarder (auto) answers once the daemon
// announced; a failed announcement is logged once and recovers.
func TestDNSForwarderBindsOnAnnounce(t *testing.T) {
	old := hostDNSOf
	hostDNSOf = func() []netip.Addr { return nil }
	t.Cleanup(func() { hostDNSOf = old })
	upstreamOverride = dnsfwd.FixedServers(fakeUpstream(t))
	t.Cleanup(func() { upstreamOverride = nil })
	t.Setenv("STATE_DIRECTORY", t.TempDir())
	res := dnsRes(fwdProfile(config.DefaultProfile, true, "onlyIfNoA"))
	res.DNS.Listen = "auto"
	res.DNS.Control = filepath.Join(t.TempDir(), "dns.sock")
	res.DNS.Cache = config.DNSCacheConfig{MaxEntries: 100, MaxTTL: config.Duration{Duration: time.Hour}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveDNS(ctx, res, discard()) }()
	if st := listenStatus(t, res.DNS.Control); st.Bound {
		t.Fatalf("auto: unbound until announced: %+v", st)
	}
	port := freeUDPPort(t)
	d := &daemon{res: res, log: discard(), gwy: runnerGateway{subnet: netip.MustParsePrefix("127.0.0.0/8")}}
	res.DNS.Listen = "127.0.0.1:" + port // what detectGateway resolves to
	log, buf := bufLogger()
	down := map[string]bool{}
	if errs := d.announceLoopRound(ctx, log, down); len(errs) != 0 {
		t.Fatalf("announce: %v", errs)
	}
	if rc, n, err := dnsfwd.Probe(ctx, res.DNS.Listen, "github.com"); err != nil || rc != "NOERROR" || n != 1 {
		t.Fatalf("lookup after announce: %s %d %v", rc, n, err)
	}
	s, _ := dnsfwd.NewControlClient(res.DNS.Control).Stats(ctx)
	if s.Listening != res.DNS.Listen {
		t.Fatalf("stats listening %q", s.Listening)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// service gone: one warning, then recovery logged once
	d.announceLoopRound(context.Background(), log, down)
	d.announceLoopRound(context.Background(), log, down)
	if strings.Count(buf.String(), "can't tell a service where to listen") != 1 {
		t.Fatalf("warn once:\n%s", buf.String())
	}
}

// The forwarder remembers the announced address and binds it on restart.
func TestDNSForwarderRestoresAddress(t *testing.T) {
	old := hostDNSOf
	hostDNSOf = func() []netip.Addr { return nil }
	t.Cleanup(func() { hostDNSOf = old })
	upstreamOverride = dnsfwd.FixedServers(fakeUpstream(t))
	t.Cleanup(func() { upstreamOverride = nil })
	t.Setenv("STATE_DIRECTORY", t.TempDir())
	res := dnsRes(fwdProfile(config.DefaultProfile, true, "onlyIfNoA"))
	res.DNS.Listen = "auto"
	res.DNS.Control = filepath.Join(t.TempDir(), "dns.sock")
	res.DNS.Cache = config.DNSCacheConfig{MaxEntries: 100, MaxTTL: config.Duration{Duration: time.Hour}}
	addr := "127.0.0.1:" + freeUDPPort(t)
	run := func(announce bool) rebind.Status {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- serveDNS(ctx, res, discard()) }()
		st := listenStatus(t, res.DNS.Control)
		if announce {
			if err := rebind.Announce(ctx, res.DNS.Control, rebind.Listen{Addr: addr, Subnet: "127.0.0.0/8"}); err != nil {
				t.Fatal(err)
			}
		}
		cancel()
		<-done
		return st
	}
	run(true)
	if st := run(false); !st.Bound || st.Addr != addr || st.Source != rebind.SourceState {
		t.Fatalf("restart: remembered address not bound: %+v", st)
	}
}

func TestSubnetOf(t *testing.T) {
	for _, c := range []struct {
		l    rebind.Listen
		want string
	}{{rebind.Listen{Addr: "10.213.0.1:53", Subnet: "10.213.0.0/16"}, "10.213.0.0/16"},
		{rebind.Listen{Addr: "10.213.7.1:53"}, "10.213.7.0/24"}, {rebind.Listen{Addr: "x"}, "invalid Prefix"}} {
		if got := subnetOf(c.l).String(); got != c.want {
			t.Errorf("%v: %s", c.l, got)
		}
	}
}
