// Package testnet starts real nodes on 127.0.0.1 for tests of the packages
// above the node: one network (a secret) and any number of nodes in it, each
// with its local API and a client for it. Nothing leaves the machine.
package testnet

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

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

	stop    func() // stops the node and its API, as a process ending would
	stopped bool
}

// Stop ends the node as a process ending would, and does not clean up after
// it: the directory stays, so a test can restart the node with
// Network.Start(l.Dir). Calling Stop again does nothing.
func (l *Live) Stop() {
	if l.stopped {
		return
	}
	l.stopped = true
	l.stop()
}

// Network is the first node and the secret every other node joins with.
type Network struct {
	t       *testing.T
	Secret  p2p.Secret
	Founder *Live // the first node; v2 has no founder role, the name stays for the tests
	// Lease is the lease every node opened after it is set gets. Zero means
	// the node's own default.
	Lease   time.Duration
	dirs    int     // makes each node's directory unique
	baseDir string  // the folder the node directories live in
	live    []*Live // every node started here, so the folder is cleaned after they stop
}

// New makes a network with one node in it. Nodes allow work from anyone.
func New(t *testing.T) *Network {
	t.Helper()
	nw := &Network{t: t}
	dir := nw.nodeDir("founder")
	secret, err := node.Init(dir, node.Setup{Name: "founder"})
	if err != nil {
		t.Fatal(err)
	}
	nw.Secret = secret
	nw.Founder = nw.start(dir)
	return nw
}

// base is the folder the network's node directories live in. On Windows,
// Stoolap's engine can hold a file for a moment after its node closes, so the
// framework's own cleanup of the folder can race with it (and only reports it
// as a test failure); the folder is removed here instead, after the test's
// nodes have closed, with a retry while a handle lingers.
func (nw *Network) base() string {
	nw.t.Helper()
	if nw.baseDir == "" {
		dir, err := os.MkdirTemp("", "imece-testnet-")
		if err != nil {
			nw.t.Fatal(err)
		}
		nw.baseDir = dir
		// The Cleanup that removes the folder must run after every node has
		// stopped. A node's own Cleanup is registered later (LIFO: it runs
		// earlier), so this one does the stopping itself first.
		nw.t.Cleanup(func() {
			for _, l := range nw.live {
				l.Stop()
			}
			for i := 0; i < 100; i++ {
				if err := os.RemoveAll(dir); err == nil {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
	return nw.baseDir
}

// nodeDir makes a new, unique directory for a node.
func (nw *Network) nodeDir(name string) string {
	nw.dirs++
	return filepath.Join(nw.base(), name+fmt.Sprintf("-%d", nw.dirs))
}

// Start opens the node in dir again, as after a restart: the same node
// directory, a new process.
func (nw *Network) Start(dir string) *Live {
	nw.t.Helper()
	return nw.start(dir)
}

func (nw *Network) start(dir string) *Live {
	t := nw.t
	t.Helper()
	n, err := node.Open(dir, node.Options{Local: true, Lease: nw.Lease})
	if err != nil {
		t.Fatal(err)
	}
	api, err := localapi.Listen(n, dir, 0)
	if err != nil {
		n.Close()
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, 2)
	go func() { _ = n.Serve(ctx); done <- struct{}{} }()
	go func() { _ = api.Serve(ctx); done <- struct{}{} }()
	l := &Live{Node: n, Dir: dir, Local: api}
	l.stop = func() {
		cancel()
		<-done
		<-done
		n.Close()
	}
	nw.live = append(nw.live, l)
	t.Cleanup(l.Stop)
	c, err := localapi.NewClient(filepath.Join(dir, localapi.FileName))
	if err != nil {
		l.stop()
		t.Fatal(err)
	}
	l.Client = c
	return l
}

// Join adds a node to the network and links it with the first node and the
// others given, as discovery would.
func (nw *Network) Join(name string, others ...*Live) *Live {
	nw.t.Helper()
	dir := nw.nodeDir(name)
	if err := node.Join(dir, node.Setup{Name: name}, nw.Secret); err != nil {
		nw.t.Fatal(err)
	}
	return nw.Link(nw.start(dir), others...)
}

// Link connects l to the founder and the others, as discovery would.
func (nw *Network) Link(l *Live, others ...*Live) *Live {
	nw.t.Helper()
	for _, o := range append([]*Live{nw.Founder}, others...) {
		if o.stopped || o == l {
			continue
		}
		// A node just started may not answer its peer API yet; reaching it
		// again after a moment is what discovery would do too.
		var err error
		for i := 0; i < 20; i++ {
			if err = l.Reach(context.Background(), o.AddrInfo()); err == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if err != nil {
			nw.t.Fatalf("reaching %s: %v", o.Name(), err)
		}
	}
	return l
}
