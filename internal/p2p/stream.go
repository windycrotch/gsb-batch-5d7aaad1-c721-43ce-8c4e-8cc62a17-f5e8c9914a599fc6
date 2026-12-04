package p2p

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

// The peer API is HTTP/1.1 on libp2p streams: one stream is one connection.
// The server side is a net.Listener fed by a stream handler; the client side
// is an http.Transport that opens streams. The handlers stay plain net/http.

// conn is a stream seen as a net.Conn.
type conn struct{ network.Stream }

type peerAddr peer.ID

func (a peerAddr) Network() string { return "libp2p" }
func (a peerAddr) String() string  { return peer.ID(a).String() }

func (c conn) LocalAddr() net.Addr  { return peerAddr(c.Conn().LocalPeer()) }
func (c conn) RemoteAddr() net.Addr { return peerAddr(c.Conn().RemotePeer()) }

// Close closes both directions; the other side reads EOF, so a request it
// holds (a long poll) sees its client go away.
func (c conn) Close() error { return c.Stream.Close() }

// Listener accepts the HTTP streams that pass the gate.
type Listener struct {
	h     host.Host
	gate  func(network.Conn) bool
	ch    chan network.Stream
	done  chan struct{}
	close sync.Once
}

// Listen starts taking HTTPProtocol streams on h. A stream whose connection
// gate refuses is reset before anything is read from it.
func Listen(h host.Host, gate func(network.Conn) bool) *Listener {
	l := &Listener{h: h, gate: gate, ch: make(chan network.Stream), done: make(chan struct{})}
	h.SetStreamHandler(HTTPProtocol, l.handle)
	return l
}

func (l *Listener) handle(s network.Stream) {
	if !l.gate(s.Conn()) {
		s.Reset()
		return
	}
	select {
	case l.ch <- s:
	case <-l.done:
		s.Reset()
	}
}

// Accept returns the next stream that passed the gate.
func (l *Listener) Accept() (net.Conn, error) {
	select {
	case s := <-l.ch:
		return conn{s}, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close stops taking streams; streams already accepted are the server's.
func (l *Listener) Close() error {
	l.close.Do(func() {
		l.h.RemoveStreamHandler(HTTPProtocol)
		close(l.done)
	})
	return nil
}

func (l *Listener) Addr() net.Addr { return peerAddr(l.h.ID()) }

type streamKey struct{}

// ConnContext is the http.Server hook that lets handlers find their stream.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	if sc, ok := c.(conn); ok {
		return context.WithValue(ctx, streamKey{}, sc.Stream)
	}
	return ctx
}

// Caller is the peer that sent a request served on a Listener, as the
// libp2p channel authenticated it. ok is false for any other request.
func Caller(r *http.Request) (peer.ID, network.Conn, bool) {
	s, ok := r.Context().Value(streamKey{}).(network.Stream)
	if !ok {
		return "", nil, false
	}
	return s.Conn().RemotePeer(), s.Conn(), true
}

// BaseURL is the URL prefix of requests made with Client; the host part is
// not used for routing (the client is bound to one peer).
const BaseURL = "http://imece"

// Client returns an HTTP client whose every connection is a stream to p,
// opened by open (which makes sure p is reachable directly and has proved
// the secret). Idle streams are kept a short while and then closed.
func Client(h host.Host, p peer.ID, open func(ctx context.Context) error) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if err := open(ctx); err != nil {
				return nil, err
			}
			s, err := h.NewStream(ctx, p, HTTPProtocol) // direct connections only
			if err != nil {
				return nil, err
			}
			return conn{s}, nil
		},
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 0, // long polls hold the answer back on purpose
		DisableCompression:    true,
	}}
}

// DirectConn returns a direct connection to p, if there is one.
func DirectConn(h host.Host, p peer.ID) network.Conn {
	for _, c := range h.Network().ConnsToPeer(p) {
		if !c.Stat().Limited {
			return c
		}
	}
	return nil
}

// WaitDirect waits until there is a direct connection to p (hole punching
// runs on its own once a relayed one exists) or ctx ends.
func WaitDirect(ctx context.Context, h host.Host, p peer.ID) error {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		if DirectConn(h, p) != nil {
			return nil
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return ErrNoDirectPath
			}
			return ctx.Err()
		case <-t.C:
		}
	}
}
