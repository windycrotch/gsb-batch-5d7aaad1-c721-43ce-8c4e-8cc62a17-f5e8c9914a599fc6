package server_test

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jumboframes/armorigo/log"
	"github.com/singchia/geminio"
	"github.com/singchia/geminio/client"
	"github.com/singchia/geminio/server"
)

// silenceLogs keeps the suite output readable; handshake failures in
// negative tests are expected and logged at warn/error.
func silenceLogs() { log.SetLevel(log.LevelError) }

// acceptOne runs one AcceptEnd call in the background.
func acceptOne(t testing.TB, ln server.Listener) <-chan acceptResult {
	t.Helper()
	ch := make(chan acceptResult, 1)
	go func() {
		end, err := ln.AcceptEnd()
		ch <- acceptResult{end, err}
	}()
	return ch
}

type acceptResult struct {
	end geminio.End
	err error
}

// dialAndAcceptN establishes n full sessions concurrently. Accepts and dials
// must overlap: waiting for all accepts before any dial would deadlock the
// listener against the test goroutine.
func dialAndAcceptN(t testing.TB, ln server.Listener, n int) ([]geminio.End, []geminio.End) {
	t.Helper()
	servers := make([]geminio.End, n)
	clients := make([]geminio.End, n)
	errs := make(chan error, n*2)
	var wg sync.WaitGroup
	wg.Add(n * 2)
	for i := 0; i < n; i++ {
		go func(idx int) {
			defer wg.Done()
			end, err := ln.AcceptEnd()
			if err != nil {
				errs <- err
				return
			}
			servers[idx] = end
		}(i)
		go func(idx int) {
			defer wg.Done()
			end, err := client.NewEnd("tcp", ln.Addr().String())
			if err != nil {
				errs <- err
				return
			}
			clients[idx] = end
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("dialAndAcceptN: %v", err)
	}
	return servers, clients
}

// dialClientEnd dials a full client End to ln.
func dialClientEnd(t testing.TB, ln server.Listener, opts ...*client.EndOptions) geminio.End {
	t.Helper()
	end, err := client.NewEnd("tcp", ln.Addr().String(), opts...)
	if err != nil {
		t.Fatalf("client.NewEnd: %v", err)
	}
	return end
}

// blackholeConn emulates a peer that vanished without a TCP RST: after
// Blackhole() every Read and Write parks until an absolute far-future
// deadline instead of touching the socket. Unlike merely closing the
// connection — which makes local socket calls fail immediately — this
// blocks the close handshake exactly like a silent network drop would.
type blackholeConn struct {
	net.Conn
	mu        sync.Mutex
	blackhole atomic.Bool
	released  chan struct{}
}

func (b *blackholeConn) Blackhole() {
	if b.blackhole.CompareAndSwap(false, true) {
		b.released = make(chan struct{})
	}
}

// Release unblocks any parked IO; test cleanup calls it so force-close can
// reclaim the writer goroutine once the bounded-close assertion is done.
func (b *blackholeConn) Release() {
	if b.blackhole.CompareAndSwap(true, false) {
		close(b.released)
	}
}

func (b *blackholeConn) Read(p []byte) (int, error) {
	if b.blackhole.Load() {
		select {
		case <-b.released:
		case <-time.After(time.Hour):
		}
	}
	return b.Conn.Read(p)
}

func (b *blackholeConn) Write(p []byte) (int, error) {
	if b.blackhole.Load() {
		// Park in our own goroutine instead of relying on socket buffer
		// pressure: loopback sockets happily absorb megabytes into kernel
		// buffers, which would let the writer finish and hide the dead-peer
		// condition. Blocking here stalls writePkt precisely where a real
		// blackholed TCP connection would stall once its buffers fill.
		<-b.released
		return len(p), b.Conn.SetWriteDeadline(time.Now().Add(time.Millisecond))
	}
	return b.Conn.Write(p)
}

func (b *blackholeConn) Close() error {
	// Unblock neither direction: a dead peer does not close our local
	// socket for us. Tests that need cleanup call Release first, then close
	// the underlying conn explicitly.
	return b.Conn.Close()
}

// clientEndOver builds a client geminio.End over an arbitrary net.Conn.
func clientEndOver(t testing.TB, nc net.Conn) geminio.End {
	t.Helper()
	dialer := func() (net.Conn, error) { return nc, nil }
	end, err := client.NewEndWithDialer(dialer)
	if err != nil {
		nc.Close()
		t.Fatalf("client.NewEndWithDialer: %v", err)
	}
	return end
}
