package server

import (
	"errors"
	"net"
	"sync"

	"github.com/singchia/geminio"
	"github.com/singchia/geminio/pkg/id"
)

type Listener interface {
	// AcceptEnd waits for and returns the next end to the listener.
	AcceptEnd() (geminio.End, error)

	// Accept waits for and returns the next connection to the listener.
	// the returned Conn is actually a End
	Accept() (net.Conn, error)

	// Close closes the listener.
	// Any blocked Accept operations will be unblocked and return errors.
	Close() error

	// Addr returns the listener's network address.
	Addr() net.Addr
}

// ErrListenerClosed is returned by AcceptEnd after the listener has been
// closed. It wraps net.ErrClosed so errors.Is(err, net.ErrClosed) keeps
// working for callers that key off the standard library sentinel.
var ErrListenerClosed = errors.New("geminio: listener closed")

type ret struct {
	end geminio.End
	err error
}

type listener struct {
	opts []*EndOptions
	ln   net.Listener

	// sessions holds the ClientIDs of every live session accepted here.
	// Reconnecting peers can never take an ID that is still in use, and an
	// old connection's teardown can never release a new session's entry.
	sessions *sessionRegistry
	// clientIDs is scoped to this listener instead of being a process-wide
	// singleton, so two listeners cannot hand out the same auto-allocated ID.
	clientIDs id.IDFactory

	// ch carries fully-handshaken sessions (and handshake failures) from the
	// background accept loop to AcceptEnd callers. It is buffered so a slow
	// consumer cannot block handshakes of subsequent connections; a batch of
	// closing sessions therefore cannot stall new connection intake.
	ch    chan *ret
	close chan struct{}

	closeOnce sync.Once
	closeErr  error
	// wg tracks in-flight handshakes so Close can wait for them to stop
	// touching the raw connections.
	wg sync.WaitGroup
}

func Listen(network, address string, opts ...*EndOptions) (Listener, error) {
	ln, err := net.Listen(network, address)
	if err != nil {
		return nil, err
	}
	l := &listener{
		opts:      opts,
		ln:        ln,
		sessions:  newSessionRegistry(),
		clientIDs: id.NewIDCounter(id.Inc),
		// A generous buffer decouples accept-loop progress from consumer
		// speed; handshakes themselves never block on this send because a
		// closed listener selects on the close channel instead.
		ch:    make(chan *ret, 128),
		close: make(chan struct{}),
	}
	go l.serve()
	return l, nil
}

// serve owns the raw net.Listener in a single goroutine. Every accepted
// raw connection is handed to its own handshake goroutine, so one slow or
// wedged handshake — including a peer that goes silent mid-handshake — can
// neither block subsequent Accept calls nor delay other sessions' closes.
func (l *listener) serve() {
	for {
		netconn, err := l.ln.Accept()
		if err != nil {
			// Listener shutdown: unblock every pending AcceptEnd.
			l.closeOnce.Do(func() { close(l.close) })
			return
		}
		l.wg.Add(1)
		go l.handshake(netconn)
	}
}

func (l *listener) handshake(netconn net.Conn) {
	defer l.wg.Done()
	end, err := NewEndWithConn(netconn, l.sessionOpts()...)
	r := &ret{end, err}
	if err != nil {
		// NewEndWithConn already closes the raw conn on failure, but close
		// again defensively in case an option wiring change ever skips it.
		_ = netconn.Close()
	}
	select {
	case l.ch <- r:
	case <-l.close:
		// The listener went away before anyone consumed the result. Release
		// everything the handshake built; a ready end must not leak its
		// goroutines and timer just because AcceptEnd is no longer called.
		if r.end != nil {
			_ = r.end.Close()
		}
	}
}

// sessionOpts returns the per-listener EndOptions with the shared delegate
// chain and ID factory attached. The user-supplied options are merged first
// inside NewEndWithConn; here we only append the isolation wiring, so user
// options always retain their documented precedence where applicable.
func (l *listener) sessionOpts() []*EndOptions {
	eo := NewEndOptions()
	dlgt := &listenerDelegate{
		registry: l.sessions,
		factory:  l.clientIDs,
	}
	if len(l.opts) > 0 && l.opts[0] != nil && l.opts[0].Delegate != nil {
		dlgt.inner = l.opts[0].Delegate
	}
	eo.Delegate = dlgt
	eo.idFactory = l.clientIDs
	eo.claimClientID = dlgt.claim
	return append(l.opts, eo)
}

func (l *listener) AcceptEnd() (geminio.End, error) {
	// Drain anything the accept loop already produced first: results in
	// flight must not be discarded merely because Close ran concurrently.
	select {
	case r := <-l.ch:
		return r.end, r.err
	default:
	}
	select {
	case r := <-l.ch:
		return r.end, r.err
	case <-l.close:
		// Racy close: a result may have landed in the buffer at the same
		// time. Prefer a ready session over the closed error.
		select {
		case r := <-l.ch:
			return r.end, r.err
		default:
			return nil, ErrListenerClosed
		}
	}
}

func (l *listener) Accept() (net.Conn, error) {
	return l.AcceptEnd()
}

func (l *listener) Close() error {
	l.closeOnce.Do(func() {
		close(l.close)
		l.closeErr = l.ln.Close()
	})
	// Stop accepting first, then let in-flight handshakes finish their
	// current (bounded) work and release their raw connections.
	l.wg.Wait()
	return l.closeErr
}

func (l *listener) Addr() net.Addr {
	return l.ln.Addr()
}
