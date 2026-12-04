// Command nattest tests the base of imece's network: can two machines on
// different networks, knowing only a shared secret, find each other through
// the public IPFS network and get a direct connection?
//
//	nattest new                 print a fresh secret
//	nattest run [-secret-file F] read the secret (from F, else stdin) and test
//
// Run "nattest run" with the same secret on both machines. Each prints how
// long finding the other took, then DIRECT or NO DIRECT PATH. On a direct
// connection only, they prove the secret to each other (/imece/auth/1 as the
// plan describes it), hold a 50 s idle request and move 32 MiB. Nothing of
// the test crosses a relay. Every run uses a throwaway identity.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p"
	dht "github.com/libp2p/go-libp2p-kad-dht"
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

	"imece/internal/p2p"
)

const (
	testProto   = "/imece/nattest/1"
	findTimeout = 4 * time.Minute
	directWait  = 90 * time.Second
	bulkMiB     = 32
	pollSeconds = 50
)

var (
	start = time.Now()
)

func logf(format string, a ...any) {
	fmt.Printf("[%6.1fs] %s\n", time.Since(start).Seconds(), fmt.Sprintf(format, a...))
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: nattest new | nattest run [-secret-file F]")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "new":
		sec, err := p2p.NewSecret()
		if err != nil {
			panic(err)
		}
		fmt.Println(sec.String())
	case "run":
		fs := flag.NewFlagSet("run", flag.ExitOnError)
		file := fs.String("secret-file", "", "file holding the secret (default: read it from stdin)")
		fs.Parse(os.Args[2:])
		secret, err := readSecret(*file)
		if err != nil {
			fmt.Fprintln(os.Stderr, "nattest:", err)
			os.Exit(2)
		}
		os.Exit(run(secret))
	default:
		fmt.Fprintln(os.Stderr, "usage: nattest new | nattest run [-secret-file F]")
		os.Exit(2)
	}
}

func readSecret(file string) (p2p.Secret, error) {
	var line string
	if file != "" {
		raw, err := os.ReadFile(file)
		if err != nil {
			return p2p.Secret{}, err
		}
		line = string(raw)
	} else {
		fmt.Fprint(os.Stderr, "secret: ")
		l, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return p2p.Secret{}, err
		}
		line = l
	}
	return p2p.ParseSecret(line)
}

// publicOnly keeps LAN and loopback addresses out of what the node announces
// on the public DHT (plan: they go to authenticated members only).
func publicOnly(addrs []ma.Multiaddr) []ma.Multiaddr {
	var out []ma.Multiaddr
	for _, a := range addrs {
		if _, err := a.ValueForProtocol(ma.P_CIRCUIT); err == nil || manet.IsPublicAddr(a) {
			out = append(out, a)
		}
	}
	return out
}

func newHost(ctx context.Context) (host.Host, *dht.IpfsDHT, error) {
	var kad *dht.IpfsDHT
	var mu sync.Mutex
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
	opts := []libp2p.Option{
		libp2p.EnableAutoRelayWithPeerSource(relays),
		libp2p.EnableHolePunching(holepunch.WithTracer(punchLog{})),
		libp2p.NATPortMap(),
		libp2p.EnableNATService(),
	}
	opts = append(opts, libp2p.AddrsFactory(publicOnly))
	h, err := libp2p.New(opts...)
	if err != nil {
		return nil, nil, err
	}
	d, err := dht.New(h, dht.Mode(dht.ModeAuto), dht.BootstrapPeers(dht.GetDefaultBootstrapPeerAddrInfos()...))
	if err != nil {
		return nil, nil, err
	}
	mu.Lock()
	kad = d
	mu.Unlock()
	for _, ai := range dht.GetDefaultBootstrapPeerAddrInfos() {
		go h.Connect(ctx, ai)
	}
	if err := d.Bootstrap(ctx); err != nil {
		return nil, nil, err
	}
	return h, d, nil
}

// punchLog prints every step of hole punching (DCUtR), so a failure says
// whether a punch was tried, to which addresses, and how it ended.
type punchLog struct{}

func (punchLog) Trace(e *holepunch.Event) {
	switch ev := e.Evt.(type) {
	case *holepunch.StartHolePunchEvt:
		logf("hole punch: start with %s, rtt %v, its addresses %v", e.Remote, ev.RTT, ev.RemoteAddrs)
	case *holepunch.HolePunchAttemptEvt:
		logf("hole punch: attempt %d", ev.Attempt)
	case *holepunch.DirectDialEvt:
		logf("hole punch: direct dial success=%v after %v %s", ev.Success, ev.EllapsedTime, ev.Error)
	case *holepunch.EndHolePunchEvt:
		logf("hole punch: end success=%v after %v %s", ev.Success, ev.EllapsedTime, ev.Error)
	case *holepunch.ProtocolErrorEvt:
		logf("hole punch: protocol error %s", ev.Error)
	default:
		logf("hole punch: %s", e.Type)
	}
}

// watchNAT prints what AutoNAT and the NAT device detection learn.
func watchNAT(h host.Host) {
	sub, err := h.EventBus().Subscribe([]any{new(event.EvtLocalReachabilityChanged), new(event.EvtNATDeviceTypeChanged)})
	if err != nil {
		return
	}
	go func() {
		for e := range sub.Out() {
			switch ev := e.(type) {
			case event.EvtLocalReachabilityChanged:
				logf("this machine is reachable from outside: %v", ev.Reachability)
				go func() {
					time.Sleep(20 * time.Second)
					logf("addresses this machine announces: %v", h.Addrs())
				}()
			case event.EvtNATDeviceTypeChanged:
				logf("NAT for %v: %v", ev.TransportProtocol, ev.NatDeviceType)
			}
		}
	}()
}

func direct(h host.Host, p peer.ID) network.Conn {
	for _, c := range h.Network().ConnsToPeer(p) {
		if !c.Stat().Limited {
			return c
		}
	}
	return nil
}

func describe(c network.Conn) string {
	kind := "public"
	if manet.IsPrivateAddr(c.RemoteMultiaddr()) {
		kind = "LAN (same network: this does not test NAT traversal)"
	}
	return fmt.Sprintf("%s, %s, %s", c.RemoteMultiaddr(), kind, c.Stat().Direction)
}

// lanPeers connects to members found on the LAN and hands them on.
type lanPeers struct {
	h     host.Host
	found chan peer.AddrInfo
}

func (l lanPeers) HandlePeerFound(ai peer.AddrInfo) {
	if ai.ID == l.h.ID() {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := l.h.Connect(ctx, ai); err == nil {
			logf("found %s on the LAN", ai.ID)
			select {
			case l.found <- ai:
			default:
			}
		}
	}()
}

// authenticate runs /imece/auth/1 as the initiator.
func authenticate(ctx context.Context, h host.Host, p peer.ID, key []byte) error {
	s, err := h.NewStream(ctx, p, p2p.AuthProtocol) // no WithAllowLimitedConn: direct connections only
	if err != nil {
		return err
	}
	defer s.Close()
	ni := make([]byte, 32)
	rand.Read(ni)
	if _, err := s.Write(ni); err != nil {
		return err
	}
	nr := make([]byte, 32)
	if _, err := io.ReadFull(s, nr); err != nil {
		return err
	}
	if _, err := s.Write(p2p.Proof(key, p2p.RoleInitiator, h.ID(), p, ni, nr)); err != nil {
		return err
	}
	got := make([]byte, 32)
	if _, err := io.ReadFull(s, got); err != nil {
		return fmt.Errorf("the other side did not prove the secret: %w", err)
	}
	if !hmac.Equal(got, p2p.Proof(key, p2p.RoleResponder, h.ID(), p, ni, nr)) {
		return errors.New("the other side's proof is wrong")
	}
	return nil
}

func run(secret p2p.Secret) int {
	ctx := context.Background()
	authKey := secret.Derive(p2p.LabelAuth)
	ns := secret.Rendezvous()
	logf("network id %s (the same on both machines)", secret.NetworkID())

	h, d, err := newHost(ctx)
	if err != nil {
		logf("cannot start: %v", err)
		return 1
	}
	defer h.Close()
	logf("this run's peer ID %s", h.ID())
	watchNAT(h)

	var (
		mu     sync.Mutex
		authed = map[peer.ID]bool{}
		done   = make(chan struct{}, 1)
	)
	// Responder side of the handshake: the peer proves first, so nothing is
	// given to a peer that does not know the secret.
	h.SetStreamHandler(p2p.AuthProtocol, func(s network.Stream) {
		defer s.Close()
		p := s.Conn().RemotePeer()
		if s.Conn().Stat().Limited {
			s.Reset()
			return
		}
		ni := make([]byte, 32)
		if _, err := io.ReadFull(s, ni); err != nil {
			return
		}
		nr := make([]byte, 32)
		rand.Read(nr)
		if _, err := s.Write(nr); err != nil {
			return
		}
		got := make([]byte, 32)
		if _, err := io.ReadFull(s, got); err != nil {
			return
		}
		if !hmac.Equal(got, p2p.Proof(authKey, p2p.RoleInitiator, p, h.ID(), ni, nr)) {
			logf("refused %s: wrong proof", p)
			s.Reset()
			return
		}
		mu.Lock()
		authed[p] = true // before answering: the initiator may open a test stream at once
		mu.Unlock()
		s.Write(p2p.Proof(authKey, p2p.RoleResponder, p, h.ID(), ni, nr))
		logf("%s proved the secret (responder side)", p)
	})
	// The test protocol, served only to authenticated peers on direct connections.
	h.SetStreamHandler(testProto, func(s network.Stream) {
		defer s.Close()
		p := s.Conn().RemotePeer()
		mu.Lock()
		ok := authed[p]
		mu.Unlock()
		if !ok || s.Conn().Stat().Limited {
			logf("refused a test stream from %s (authenticated=%v, relayed=%v)", p, ok, s.Conn().Stat().Limited)
			s.Reset()
			return
		}
		r := bufio.NewReader(s)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			var n int
			switch {
			case strings.HasPrefix(line, "sleep "):
				fmt.Sscanf(line, "sleep %d", &n)
				time.Sleep(time.Duration(n) * time.Second)
				fmt.Fprintf(s, "slept %d\n", n)
			case strings.HasPrefix(line, "bulk "):
				fmt.Sscanf(line, "bulk %d", &n)
				buf := make([]byte, 1<<20)
				for i := 0; i < n; i++ {
					if _, err := s.Write(buf); err != nil {
						return
					}
				}
				logf("served the %d MiB transfer to %s", n, p)
				select {
				case done <- struct{}{}:
				default:
				}
				return
			}
		}
	})

	// Members on the same LAN find each other by mDNS: libp2p drops private
	// addresses learned over a public connection, and most routers do not
	// let a machine reach a neighbour through their own public address. The
	// service name is derived from the secret; it reveals nothing about it.
	lanName := secret.LANName()
	lan := make(chan peer.AddrInfo, 4)
	if err := mdns.NewMdnsService(h, lanName, lanPeers{h: h, found: lan}).Start(); err != nil {
		logf("LAN discovery is off: %v", err)
	}

	rd := drouting.NewRoutingDiscovery(d)
	go func() {
		time.Sleep(10 * time.Second) // let the DHT fill its table first
		dutil.Advertise(ctx, rd, ns)
	}()

	// Find another holder of the secret, on the LAN or on the rendezvous key.
	// The rendezvous key also lists peers of earlier runs that are gone
	// (provider records live for hours), so every candidate is tried and only
	// one that answers counts.
	cands := make(chan peer.AddrInfo, 16)
	go func() {
		seen := map[peer.ID]bool{}
		for time.Since(start) < findTimeout {
			fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			if ch, err := rd.FindPeers(fctx, ns); err == nil {
				for ai := range ch {
					if ai.ID != h.ID() && !seen[ai.ID] {
						seen[ai.ID] = true
						cands <- ai
					}
				}
			}
			cancel()
			time.Sleep(5 * time.Second)
		}
	}()
	var other peer.AddrInfo
	deadline := time.After(findTimeout)
	for other.ID == "" {
		select {
		case ai := <-lan:
			other = ai
		case ai := <-cands:
			if len(ai.Addrs) == 0 {
				fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
				found, err := d.FindPeer(fctx, ai.ID)
				cancel()
				if err != nil {
					logf("candidate %s: no addresses (%v)", ai.ID, err)
					continue
				}
				ai = found
			}
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := h.Connect(cctx, ai) // through a relay if need be
			cancel()
			if err != nil {
				logf("candidate %s does not answer (a stale record?): %.120s", ai.ID, err)
				continue
			}
			other = ai
		case <-done: // the other side found us first and ran the test
			fmt.Println("RESULT: DIRECT (the other machine ran the test against this one; see its output)")
			return 0
		case <-deadline:
			logf("no other member answered in %v", findTimeout)
			fmt.Println("RESULT: NOT FOUND")
			return 1
		}
	}
	found := time.Since(start)
	logf("reached %s after %.0fs", other.ID, found.Seconds())

	// Wait for hole punching to give a direct connection.
	for _, c := range h.Network().ConnsToPeer(other.ID) {
		logf("connected: %s (relayed=%v); waiting up to %v for a direct connection", c.RemoteMultiaddr(), c.Stat().Limited, directWait)
	}
	var conn network.Conn
	t0 := time.Now()
	for time.Since(t0) < directWait {
		if conn = direct(h, other.ID); conn != nil {
			break
		}
		time.Sleep(time.Second)
	}
	if conn == nil {
		for _, c := range h.Network().ConnsToPeer(other.ID) {
			logf("connection that stayed relayed: %s", c.RemoteMultiaddr())
		}
		fmt.Printf("RESULT: NO DIRECT PATH (found after %.0fs; no direct connection within %v)\n", found.Seconds(), directWait)
		return 1
	}
	logf("direct connection after %.1fs: %s", time.Since(t0).Seconds(), describe(conn))

	if err := authenticate(ctx, h, other.ID, authKey); err != nil {
		logf("handshake: %v", err)
		fmt.Println("RESULT: DIRECT, BUT THE HANDSHAKE FAILED")
		return 1
	}
	mu.Lock()
	authed[other.ID] = true
	mu.Unlock()
	logf("both sides proved the secret")

	// One side tests, the other serves: the one with the smaller peer ID tests.
	if h.ID() > other.ID {
		logf("the other side runs the test; serving it")
		select {
		case <-done:
			time.Sleep(time.Second)
			fmt.Printf("RESULT: DIRECT via %s; found after %.0fs; served the other side's test (see its output for the numbers)\n", describe(conn), found.Seconds())
			return 0
		case <-time.After(3 * time.Minute):
			fmt.Println("RESULT: DIRECT, BUT THE OTHER SIDE'S TEST NEVER FINISHED")
			return 1
		}
	}

	s, err := h.NewStream(ctx, other.ID, testProto)
	if err != nil {
		logf("test stream: %v", err)
		return 1
	}
	r := bufio.NewReader(s)
	t1 := time.Now()
	fmt.Fprintf(s, "sleep %d\n", pollSeconds)
	line, err := r.ReadString('\n')
	pollOK := err == nil && strings.TrimSpace(line) == fmt.Sprintf("slept %d", pollSeconds)
	logf("%d s idle request: ok=%v (%.1fs, err=%v)", pollSeconds, pollOK, time.Since(t1).Seconds(), err)
	t2 := time.Now()
	fmt.Fprintf(s, "bulk %d\n", bulkMiB)
	n, err := io.Copy(io.Discard, io.LimitReader(r, bulkMiB<<20))
	secs := time.Since(t2).Seconds()
	s.Close()
	bulkOK := n == bulkMiB<<20
	logf("%d MiB transfer: got %.1f MiB in %.1fs (%.1f MiB/s), err=%v", bulkMiB, float64(n)/(1<<20), secs, float64(n)/(1<<20)/secs, err)
	if c := direct(h, other.ID); c == nil || c.Stat().Limited {
		logf("warning: the connection is no longer direct")
	}
	var conns bytes.Buffer
	fmt.Fprintf(&conns, "RESULT: DIRECT via %s; found after %.0fs; idle request ok=%v; %d MiB ok=%v", describe(conn), found.Seconds(), pollOK, bulkMiB, bulkOK)
	fmt.Println(conns.String())
	// Give the other side a moment to log the end of the transfer.
	time.Sleep(3 * time.Second)
	if !pollOK || !bulkOK {
		return 1
	}
	return 0
}
