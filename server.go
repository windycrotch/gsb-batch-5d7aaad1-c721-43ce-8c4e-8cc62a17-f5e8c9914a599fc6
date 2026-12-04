package main

import (
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// connStage identifies which phase of its lifecycle a connection is in.
type connStage int32

const (
	stageHandshake connStage = iota
	stageDial
	stageForward
	stageClosed
)

func (s connStage) String() string {
	switch s {
	case stageHandshake:
		return "handshake"
	case stageDial:
		return "dial"
	case stageForward:
		return "forward"
	case stageClosed:
		return "closed"
	}
	return "unknown"
}

// Server states.
const (
	serverAccepting int32 = iota
	serverDraining
	serverForceClosed
)

// forwardLinger is how long the remaining forwarding direction may continue
// after the first direction has finished, before both ends are closed.
const forwardLinger = 30 * time.Second

const defaultDialTimeout = 10 * time.Second

// trackedConn holds the resources of one proxied connection.
type trackedConn struct {
	id     uint64
	client *net.TCPConn
	target net.Conn
	stage  int32 // atomic connStage
	once   sync.Once
}

func (c *trackedConn) setStage(s connStage) { atomic.StoreInt32(&c.stage, int32(s)) }
func (c *trackedConn) getStage() connStage  { return connStage(atomic.LoadInt32(&c.stage)) }

// close closes both ends exactly once; safe to call from any goroutine.
func (c *trackedConn) close() {
	c.once.Do(func() {
		if c.client != nil {
			_ = c.client.Close()
		}
		if c.target != nil {
			_ = c.target.Close()
		}
	})
}

// Server is a SOCKS5 proxy server with managed connection lifecycle:
// connections are tracked from accept to teardown, shutdown first drains
// in-flight connections within a configurable window and then force-closes
// the rest.
type Server struct {
	listener    *net.TCPListener
	user        string
	password    string
	drain       time.Duration
	dialTimeout time.Duration

	state  int32 // atomic server* state
	nextID uint64

	mu    sync.Mutex
	conns map[uint64]*trackedConn
	wg    sync.WaitGroup
}

// NewServer creates a Server listening on listenAddr (e.g. ":1080").
// drain is the window in-flight connections get to finish after shutdown
// begins; drain <= 0 closes them immediately.
func NewServer(listenAddr, user, password string, drain time.Duration) (*Server, error) {
	addr, err := net.ResolveTCPAddr("tcp", listenAddr)
	if err != nil {
		return nil, err
	}
	ln, err := net.ListenTCP("tcp", addr)
	if err != nil {
		return nil, err
	}
	return &Server{
		listener:    ln,
		user:        user,
		password:    password,
		drain:       drain,
		dialTimeout: defaultDialTimeout,
		conns:       make(map[uint64]*trackedConn),
	}, nil
}

// Addr returns the listener address.
func (s *Server) Addr() string { return s.listener.Addr().String() }

func (s *Server) isStopping() bool { return atomic.LoadInt32(&s.state) != serverAccepting }

// Serve accepts connections until the listener is closed by Shutdown or
// ForceClose. Connections arriving while draining are rejected immediately.
func (s *Server) Serve() {
	for {
		conn, err := s.listener.AcceptTCP()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				logInfo("listener closed, exiting accept loop")
				return
			}
			logError("accept tcp: %s", err)
			continue
		}
		if !s.addConn(conn) {
			// Server is draining: reject instead of letting the client hang.
			logInfo("rejecting new connection from %s: server is shutting down", conn.RemoteAddr())
			_ = conn.Close()
		}
	}
}

// addConn registers conn and starts its handler. It returns false when the
// server is already shutting down, in which case the caller must close conn.
func (s *Server) addConn(conn *net.TCPConn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isStopping() {
		return false
	}
	id := atomic.AddUint64(&s.nextID, 1)
	c := &trackedConn{id: id, client: conn}
	s.conns[id] = c
	s.wg.Add(1)
	go s.handleConn(c)
	return true
}

func (s *Server) removeConn(c *trackedConn) {
	s.mu.Lock()
	delete(s.conns, c.id)
	s.mu.Unlock()
}

func (s *Server) activeConns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// handleConn runs one connection through handshake, dial and forwarding.
func (s *Server) handleConn(c *trackedConn) {
	defer crashLog()
	defer s.wg.Done()
	defer s.removeConn(c)

	clientAddr := c.client.RemoteAddr().String()
	targetAddr := ""
	reason := "finished"
	defer func() {
		endStage := c.getStage()
		c.setStage(stageClosed)
		c.close()
		logInfo("conn %d closed: client=%s target=%s stage=%s reason=%s",
			c.id, clientAddr, targetAddr, endStage, reason)
	}()

	if err := socks5Handshake(c.client, s.user, s.password); err != nil {
		reason = "handshake failed: " + err.Error()
		logError("conn %d handshake from %s failed: %s", c.id, clientAddr, err)
		return
	}

	var err error
	targetAddr, err = socks5ReadRequest(c.client)
	if err != nil {
		reason = "request parse failed: " + err.Error()
		logError("conn %d request from %s failed: %s", c.id, clientAddr, err)
		return
	}

	c.setStage(stageDial)
	logInfo("conn %d: client %s requested target %s", c.id, clientAddr, targetAddr)

	// Dial before replying, so a failure produces a proper SOCKS5 error
	// reply instead of a success reply followed by a reset.
	target, err := net.DialTimeout("tcp", targetAddr, s.dialTimeout)
	if err != nil {
		reason = "dial failed: " + err.Error()
		rep := socks5RepForDialErr(err)
		logInfo("conn %d dial %s failed: %s (reply code %d)", c.id, targetAddr, err, rep)
		if werr := socks5WriteReply(c.client, rep, nil); werr != nil {
			logError("conn %d send failure reply: %s", c.id, werr)
		}
		return
	}
	c.target = target

	bindAddr, _ := target.LocalAddr().(*net.TCPAddr)
	if err := socks5WriteReply(c.client, socks5RepSucceeded, bindAddr); err != nil {
		reason = "send success reply failed: " + err.Error()
		logError("conn %d send success reply: %s", c.id, err)
		return
	}

	c.setStage(stageForward)
	logInfo("conn %d forwarding %s <-> %s", c.id, clientAddr, targetAddr)
	reason = s.forward(c)
}

// forward copies data in both directions. When one direction ends, its EOF
// is propagated to the peer (half-close); the other direction gets a grace
// period to flush before both ends are closed, so neither goroutine can
// block forever.
func (s *Server) forward(c *trackedConn) string {
	done := make(chan string, 2)
	go pipe(c.target, c.client, done) // client -> target
	go pipe(c.client, c.target, done) // target -> client

	first := <-done
	timer := time.NewTimer(forwardLinger)
	select {
	case <-done:
		timer.Stop()
	case <-timer.C:
		logInfo("conn %d: lingering forward direction exceeded %s, closing", c.id, forwardLinger)
		c.close()
		<-done
	}
	return "forwarding finished (" + first + ")"
}

// pipe copies src -> dst, then propagates EOF with a half-close on dst.
func pipe(dst, src net.Conn, done chan<- string) {
	defer crashLog()
	_, _ = io.Copy(dst, src)
	if tc, ok := dst.(*net.TCPConn); ok {
		_ = tc.CloseWrite()
	} else {
		_ = dst.Close()
	}
	done <- "one direction finished"
}

// Shutdown stops accepting new connections and waits up to the drain window
// for in-flight connections to finish. Connections still active when the
// window expires are force-closed and logged. It returns once every
// connection resource has been released.
func (s *Server) Shutdown() {
	s.mu.Lock()
	if atomic.LoadInt32(&s.state) != serverAccepting {
		s.mu.Unlock()
		return
	}
	atomic.StoreInt32(&s.state, serverDraining)
	s.mu.Unlock()

	logInfo("shutdown: listener closing, draining up to %s (%d in-flight connection(s))", s.drain, s.activeConns())
	_ = s.listener.Close()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	if s.drain > 0 {
		select {
		case <-done:
			logInfo("shutdown: all in-flight connections drained")
		case <-time.After(s.drain):
			logInfo("shutdown: drain window %s expired with %d connection(s) still active", s.drain, s.activeConns())
			s.forceCloseConns("drain window expired")
		}
	} else {
		s.forceCloseConns("drain disabled")
	}
	<-done
	logInfo("shutdown: complete, all connection resources released")
}

// ForceClose immediately closes the listener and every in-flight
// connection without waiting for the drain window. It is safe to call
// while Shutdown is in progress (e.g. on a second signal).
func (s *Server) ForceClose() {
	s.mu.Lock()
	if atomic.LoadInt32(&s.state) == serverForceClosed {
		s.mu.Unlock()
		return
	}
	atomic.StoreInt32(&s.state, serverForceClosed)
	s.mu.Unlock()

	logInfo("force close: closing listener and all in-flight connections immediately")
	_ = s.listener.Close()
	s.forceCloseConns("forced shutdown")
}

func (s *Server) forceCloseConns(reason string) {
	s.mu.Lock()
	conns := make([]*trackedConn, 0, len(s.conns))
	for _, c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		client := ""
		if c.client != nil && c.client.RemoteAddr() != nil {
			client = c.client.RemoteAddr().String()
		}
		logInfo("force closing conn %d: client=%s stage=%s reason=%s", c.id, client, c.getStage(), reason)
		c.close()
	}
}

// Wait blocks until all tracked connections have finished.
func (s *Server) Wait() { s.wg.Wait() }
