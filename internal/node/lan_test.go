package node

import (
	"fmt"
	"slices"
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
)

func addrs(t *testing.T, texts ...string) []ma.Multiaddr {
	t.Helper()
	var out []ma.Multiaddr
	for _, s := range texts {
		a, err := ma.NewMultiaddr(s)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

// A node behind NAT has more relay addresses than fit in the list it tells
// members; its LAN address must still be in it, and loopback must not.
func TestOwnAddrsKeepLANAddressesBeforeRelays(t *testing.T) {
	iface := addrs(t,
		"/ip4/127.0.0.1/tcp/9715",
		"/ip6/::1/tcp/9715",
		"/ip6/fe80::1/tcp/9715",
		"/ip4/192.168.88.41/tcp/9715",
		"/ip4/192.168.88.41/udp/9715/quic-v1",
	)
	const relayID = "12D3KooWMxbKcFa6RktMbVXyKDyHKYYZA2zPppqEV4zjxF4tTvr3"
	relay := "/ip4/13.140.220.36/tcp/4001/p2p/" + relayID + "/p2p-circuit"
	public := addrs(t, relay)
	for i := range 2 * maxAddrs {
		public = append(public, addrs(t, fmt.Sprintf("/ip4/13.140.221.%d/tcp/4001/p2p/%s/p2p-circuit", i, relayID))...)
	}

	got := pickAddrs(iface, public)
	if len(got) != maxAddrs {
		t.Fatalf("got %d addresses, want %d", len(got), maxAddrs)
	}
	for _, want := range []string{"/ip4/192.168.88.41/tcp/9715", "/ip4/192.168.88.41/udp/9715/quic-v1", relay} {
		if !slices.Contains(got, want) {
			t.Errorf("%s is missing from %v", want, got)
		}
	}
	for _, s := range []string{"/ip4/127.0.0.1/tcp/9715", "/ip6/::1/tcp/9715", "/ip6/fe80::1/tcp/9715"} {
		if slices.Contains(got, s) {
			t.Errorf("%s should not be told to members", s)
		}
	}
}

// mDNS reports a peer only once. The addresses it found must stay among
// those the node tries later, after the first connection is gone.
func TestLANAddressesAreTriedLater(t *testing.T) {
	nw := newNetwork(t)
	other := nw.node("other", nw.secret)
	lan := addrs(t, "/ip4/192.168.88.41/tcp/9715", "/ip4/192.168.88.41/udp/9715/quic-v1")
	nw.founder.sawOnLAN(peer.AddrInfo{ID: other.net.Host.ID(), Addrs: lan})

	known := nw.founder.knownAddrs(other.net.Host.ID())
	for _, want := range lan {
		if !slices.ContainsFunc(known, want.Equal) {
			t.Errorf("%s is missing from the addresses to try: %v", want, known)
		}
	}
}
