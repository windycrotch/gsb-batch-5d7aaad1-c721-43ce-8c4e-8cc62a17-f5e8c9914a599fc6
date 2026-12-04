package p2p

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p"
	dht "github.com/libp2p/go-libp2p-kad-dht"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/event"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/discovery/mdns"
	drouting "github.com/libp2p/go-libp2p/p2p/discovery/routing"
	dutil "github.com/libp2p/go-libp2p/p2p/discovery/util"
	"github.com/libp2p/go-libp2p/p2p/protocol/holepunch"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
)

// DefaultPort is the UDP and TCP port a node listens on when it is free; a
// fixed port lets a user forward it and keeps NAT mappings stable.
const DefaultPort = 9715

// Config sets up a host.
type Config struct {
	Key  crypto.PrivKey
	Port int // 0 means DefaultPort, falling back to any free port

	// Local is for tests: listen on loopback only, with no DHT, relays, hole
	// punching, mDNS or port mapping. Nothing leaves the machine.
	Local bool

	// Trace, when set, hears what the host learns about the network:
	// reachability, the NAT's type, and hole punching with the peers
	// TracePeer accepts. A host reachable from outside gets relayed
	// connections from strangers on the IPFS network and libp2p tries to
	// punch through to each; those are not worth a line.
	Trace     func(format string, args ...any)
	TracePeer func(peer.ID) bool
}

type punchTrace struct {
	f    func(string, ...any)
	keep func(peer.ID) bool
}

func (t punchTrace) Trace(e *holepunch.Event) {
	if t.keep != nil && !t.keep(e.Remote) {
		return
	}
	switch ev := e.Evt.(type) {
	case *holepunch.StartHolePunchEvt:
		t.f("hole punch with %s: start (rtt %v)", e.Remote, ev.RTT)
	case *holepunch.EndHolePunchEvt:
		if ev.Success {
			t.f("hole punch with %s: succeeded after %v", e.Remote, ev.EllapsedTime)
		} else {
			t.f("hole punch with %s: failed after %v: %s", e.Remote, ev.EllapsedTime, ev.Error)
		}
	case *holepunch.ProtocolErrorEvt:
		t.f("hole punch with %s: protocol error %s", e.Remote, ev.Error)
	}
}

func watchReachability(h host.Host, trace func(string, ...any)) {
	sub, err := h.EventBus().Subscribe([]any{new(event.EvtLocalReachabilityChanged), new(event.EvtNATDeviceTypeChanged)})
	if err != nil {
		return
	}
	go func() {
		defer sub.Close()
		// The NAT type estimate wavers between a value and "unknown" as
		// observations age out; only a change between known values is news.
		nat := map[network.NATTransportProtocol]network.NATDeviceType{}
		for e := range sub.Out() {
			switch ev := e.(type) {
			case event.EvtLocalReachabilityChanged:
				trace("reachable from outside: %v", ev.Reachability)
			case event.EvtNATDeviceTypeChanged:
				if ev.NatDeviceType == network.NATDeviceTypeUnknown || nat[ev.TransportProtocol] == ev.NatDeviceType {
					continue
				}
				nat[ev.TransportProtocol] = ev.NatDeviceType
				trace("NAT for %v: %v", ev.TransportProtocol, ev.NatDeviceType)
			}
		}
	}()
}

// Node is a running host and, unless Local, its DHT.
type Node struct {
	Host host.Host
	DHT  *dht.IpfsDHT // nil when Local
}

func listenAddrs(port int) []string {
	return []string{
		fmt.Sprintf("/ip4/0.0.0.0/udp/%d/quic-v1", port),
		fmt.Sprintf("/ip6/::/udp/%d/quic-v1", port),
		fmt.Sprintf("/ip4/0.0.0.0/tcp/%d", port),
		fmt.Sprintf("/ip6/::/tcp/%d", port),
	}
}

// publicOnly keeps LAN and loopback addresses out of what the node tells the
// public network; members on a LAN find each other by mDNS instead.
func publicOnly(addrs []ma.Multiaddr) []ma.Multiaddr {
	var out []ma.Multiaddr
	for _, a := range addrs {
		if _, err := a.ValueForProtocol(ma.P_CIRCUIT); err == nil || manet.IsPublicAddr(a) {
			out = append(out, a)
		}
	}
	return out
}

// portFree says whether nothing holds the UDP and TCP port. libp2p binds with
// SO_REUSEPORT, so a second node on one machine would otherwise share the
// port with the first and receive part of its packets.
func portFree(port int) bool {
	u, err := net.ListenPacket("udp", fmt.Sprintf(":%d", port))
	if err != nil {
		return false
	}
	u.Close()
	l, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return false
	}
	l.Close()
	return true
}

// NewHost starts a host. Outside tests it joins the public IPFS DHT as a
// client: it uses public nodes to find members and public relays to meet
// them, and serves the public network nothing (no DHT records, no relay, no
// NAT checks for others).
func NewHost(ctx context.Context, cfg Config) (*Node, error) {
	if cfg.Local {
		h, err := libp2p.New(libp2p.Identity(cfg.Key),
			libp2p.ListenAddrStrings("/ip4/127.0.0.1/udp/0/quic-v1", "/ip4/127.0.0.1/tcp/0"),
			libp2p.DisableRelay())
		if err != nil {
			return nil, err
		}
		return &Node{Host: h}, nil
	}
	var (
		mu  sync.Mutex
		kad *dht.IpfsDHT
	)
	// Relays are taken from the DHT's routing table: public IPFS nodes that
	// offer limited relaying, used only to meet before hole punching.
	relays := func(ctx context.Context, num int) <-chan peer.AddrInfo {
		out := make(chan peer.AddrInfo, num)
		go func() {
			defer close(out)
			mu.Lock()
			d := kad
			mu.Unlock()
			if d == nil {
				return
			}
			for _, p := range d.RoutingTable().ListPeers() {
				if num == 0 {
					return
				}
				if ai := d.Host().Peerstore().PeerInfo(p); len(ai.Addrs) > 0 {
					select {
					case out <- ai:
						num--
					case <-ctx.Done():
						return
					}
				}
			}
		}()
		return out
	}
	punching := libp2p.EnableHolePunching()
	if cfg.Trace != nil {
		punching = libp2p.EnableHolePunching(holepunch.WithTracer(punchTrace{cfg.Trace, cfg.TracePeer}))
	}
	build := func(port int) (host.Host, error) {
		return libp2p.New(
			libp2p.Identity(cfg.Key),
			libp2p.ListenAddrStrings(listenAddrs(port)...),
			libp2p.EnableAutoRelayWithPeerSource(relays),
			punching,
			libp2p.NATPortMap(),
			libp2p.AddrsFactory(publicOnly),
		)
	}
	port := cfg.Port
	if port == 0 {
		port = DefaultPort
		if !portFree(port) {
			port = 0 // another program (or node) has it: any free port
		}
	}
	h, err := build(port)
	if err != nil {
		return nil, err
	}
	if cfg.Trace != nil {
		watchReachability(h, cfg.Trace)
	}
	d, err := dht.New(h, dht.Mode(dht.ModeClient), dht.BootstrapPeers(dht.GetDefaultBootstrapPeerAddrInfos()...))
	if err != nil {
		h.Close()
		return nil, err
	}
	mu.Lock()
	kad = d
	mu.Unlock()
	for _, ai := range dht.GetDefaultBootstrapPeerAddrInfos() {
		go h.Connect(ctx, ai)
	}
	if err := d.Bootstrap(ctx); err != nil {
		h.Close()
		return nil, err
	}
	return &Node{Host: h, DHT: d}, nil
}

// Close stops the DHT and the host.
func (n *Node) Close() error {
	if n.DHT != nil {
		n.DHT.Close()
	}
	return n.Host.Close()
}

// Where a candidate was found.
const (
	FoundLAN        = "lan"
	FoundRendezvous = "rendezvous"
)

// Discover advertises this node under the secret's rendezvous key and on the
// LAN, and hands every peer it finds there to found, with where it was found,
// until ctx ends. The rendezvous key also lists peers that are gone (provider
// records live for hours); found must cope with candidates that do not
// answer. A LAN discovery that cannot start is reported through trace.
func (n *Node) Discover(ctx context.Context, s Secret, found func(peer.AddrInfo, string), trace func(string, ...any)) {
	if n.DHT == nil {
		return
	}
	lan := mdns.NewMdnsService(n.Host, s.LANName(), notifee(func(ai peer.AddrInfo) {
		if ai.ID != n.Host.ID() {
			found(ai, FoundLAN)
		}
	}))
	if err := lan.Start(); err == nil {
		go func() { <-ctx.Done(); lan.Close() }()
	} else if trace != nil {
		trace("LAN discovery is off: %v", err)
	}
	rd := drouting.NewRoutingDiscovery(n.DHT)
	ns := s.Rendezvous()
	go func() {
		select { // let the DHT fill its routing table first
		case <-time.After(10 * time.Second):
		case <-ctx.Done():
			return
		}
		dutil.Advertise(ctx, rd, ns)
	}()
	go func() {
		for {
			fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			if ch, err := rd.FindPeers(fctx, ns); err == nil {
				for ai := range ch {
					if ai.ID != n.Host.ID() {
						found(ai, FoundRendezvous)
					}
				}
			}
			cancel()
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Minute):
			}
		}
	}()
}

type notifee func(peer.AddrInfo)

func (f notifee) HandlePeerFound(ai peer.AddrInfo) { f(ai) }
