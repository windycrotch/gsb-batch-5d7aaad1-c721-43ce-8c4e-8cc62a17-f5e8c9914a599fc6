// Package testnet starts real nodes on 127.0.0.1 for tests of the packages
// above the node: one network (a secret) and any number of nodes in it, each
// with its local API and a client for it. Nothing leaves the machine.
package testnet

import (
	"context"
	"path/filepath"
	"testing"

	"imece/internal/localapi"
	"imece/internal/node"
	"imece/internal/p2p"
)

// Live is a running node with its local API.
type Live struct {
	*node.Node
	Dir    string
	Local  *localapi.Server
	Client *localapi.Client
}

// Network is the first node and the secret every other node joins with.
type Network struct {
	t       *testing.T
	Secret  p2p.Secret
	Founder *Live // the first node; v2 has no founder role, the name stays for the tests
}

// New makes a network with one node in it. Nodes allow work from anyone.
func New(t *testing.T) *Network {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "founder")
	secret, err := node.Init(dir, node.Setup{Name: "founder"})
	if err != nil {
		t.Fatal(err)
	}
	return &Network{t: t, Secret: secret, Founder: start(t, dir)}
}

func start(t *testing.T, dir string) *Live {
	t.Helper()
	n, err := node.Open(dir, node.Options{Local: true})
	if err != nil {
		t.Fatal(err)
	}
	api, err := localapi.Listen(n, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, 2)
	go func() { _ = n.Serve(ctx); done <- struct{}{} }()
	go func() { _ = api.Serve(ctx); done <- struct{}{} }()
	t.Cleanup(func() {
		cancel()
		<-done
		<-done
		n.Close()
	})
	c, err := localapi.NewClient(filepath.Join(dir, localapi.FileName))
	if err != nil {
		t.Fatal(err)
	}
	return &Live{Node: n, Dir: dir, Local: api, Client: c}
}

// Join adds a node to the network and links it with the first node and the
// others given, as discovery would.
func (nw *Network) Join(name string, others ...*Live) *Live {
	nw.t.Helper()
	dir := filepath.Join(nw.t.TempDir(), name)
	if err := node.Join(dir, node.Setup{Name: name}, nw.Secret); err != nil {
		nw.t.Fatal(err)
	}
	l := start(nw.t, dir)
	for _, o := range append([]*Live{nw.Founder}, others...) {
		if err := l.Reach(context.Background(), o.AddrInfo()); err != nil {
			nw.t.Fatal(err)
		}
	}
	return l
}
