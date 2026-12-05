package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kernelshard/expose/internal/pool"
	"github.com/kernelshard/expose/internal/server/protocol"
)

// Server manages the self-hosted tunnel server.
// holds the state of the server and handles incoming connections.
type Server struct {
	domain            string
	controlPort       int           // port for client connections
	publicPort        int           // port for public http connections
	token             string        // auth token required for tunnel registry(optional)
	controlTimeout    time.Duration // after this duration of no client activity, connection is closed
	handshakeTimeout  time.Duration
	maxHandshakeBytes int

	tunnels         sync.Map // map[string]ClientConnection (one entry per live subdomain generation)
	controlListener net.Listener
	publicListener  net.Listener
	ready           chan struct{}

	// epoch is a monotonic counter assigning a fresh generation number to every
	// registration. The cryptographically random sessionSecret is the wire-level
	// generation identity; epoch makes generations observable inside the server.
	epoch atomic.Uint64

	// shutdownCh is closed once when the server begins shutting down. Every
	// waiter selects on it so queued visitor requests fail immediately with
	// 503 instead of waiting for the data-connection timeout.
	shutdownCh   chan struct{}
	shutdownOnce sync.Once

	// shutdownTimeout is the grace period granted to connections already
	// bidirectionally forwarding when shutdown starts. Stuck forwards are
	// force-closed after it elapses, keeping Start's return inside the 5s
	// shutdown budget.
	shutdownTimeout time.Duration

	// forwards tracks visitor<->tunnel pairs currently in bidirectional copy.
	forwards *forwardRegistry

	// waitingVisitors counts visitor requests currently blocked waiting for a
	// parked data connection. It is observable for lifecycle tests and makes
	// the wait/cancellation state explicit.
	waitingVisitors atomic.Int64
}

const (
	defaultDataConnBuffer   = 10
	defaultControlTimeout   = 60 * time.Second // after this duration of no client activity, connection is closed
	defaultHandshakeTimeout = 5 * time.Second
	maxHandshakeBytes       = 4 * 1024 // 4kb max handshake

	// visitorWaitTimeout is the backstop for a visitor waiting for a parked
	// data connection when the session is alive and no data socket is available.
	visitorWaitTimeout = 5 * time.Second

	// defaultShutdownDrain is the natural-end grace for in-flight forwards.
	// It is intentionally well below the required 5s shutdown budget so that
	// Start returns promptly even on a loaded machine.
	defaultShutdownDrain = 2 * time.Second

	// forceCloseSettle is the bounded wait after force-closing stuck forwards
	// for their copy goroutines to unwind and unregister.
	forceCloseSettle = 250 * time.Millisecond

	shutdownUnavailableMessage = "503 Service Unavailable: server is shutting down"
	sessionGoneMessage         = "502 Bad Gateway: tunnel session is no longer registered"
)

// sessionState holds the lifecycle shared by all copies of a generation's
// ClientConnection value stored in sync.Map. Channels and pointers are shared
// by value copies, so the mutex/closed flag coordinate queue invalidation
// between the control cleanup, data-socket handoff and shutdown sweep.
type sessionState struct {
	// done is closed exactly once when the generation is invalidated
	// (control disconnect, heartbeat timeout, replacement sweep or shutdown).
	done chan struct{}

	mu     sync.Mutex
	closed bool
}

func newSessionState() *sessionState {
	return &sessionState{done: make(chan struct{})}
}

// invalidate marks the generation dead, closes done and closes every data
// connection still parked in its queue. It is idempotent and safe for
// concurrent callers.
func (st *sessionState) invalidate(dataConns chan net.Conn) {
	if st == nil {
		return
	}
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	st.closed = true
	close(st.done)

	// Drain the queue while holding the lock: enqueueDataConn refuses new
	// handoffs once closed, so no connection can be added after this drain.
	for {
		select {
		case dc := <-dataConns:
			_ = dc.Close()
		default:
			st.mu.Unlock()
			return
		}
	}
}

// isClosed reports whether the generation has been invalidated.
func (st *sessionState) isClosed() bool {
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.closed
}

// activeForward is a visitor connection paired with the tunnel data connection
// currently streaming between them.
type activeForward struct {
	visitor net.Conn
	tunnel  net.Conn
}

// forwardRegistry tracks in-flight bidirectional forwards so shutdown can wait
// briefly for natural completion and then force-close stuck pairs.
type forwardRegistry struct {
	mu     sync.Mutex
	active map[*activeForward]struct{}
}

func newForwardRegistry() *forwardRegistry {
	return &forwardRegistry{active: make(map[*activeForward]struct{})}
}

func (r *forwardRegistry) add(f *activeForward) {
	r.mu.Lock()
	r.active[f] = struct{}{}
	r.mu.Unlock()
}

func (r *forwardRegistry) remove(f *activeForward) {
	r.mu.Lock()
	delete(r.active, f)
	r.mu.Unlock()
}

func (r *forwardRegistry) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.active)
}

func (r *forwardRegistry) snapshot() []*activeForward {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*activeForward, 0, len(r.active))
	for f := range r.active {
		out = append(out, f)
	}
	return out
}

// forceCloseAll closes both ends of every tracked forward. Closing either end
// unblocks the io.Copy loops, which then tear the pair down symmetrically.
func (r *forwardRegistry) forceCloseAll() {
	for _, f := range r.snapshot() {
		_ = f.visitor.Close()
		_ = f.tunnel.Close()
	}
}

// waitDrained polls until no forwards remain or the timeout elapses.
func (r *forwardRegistry) waitDrained(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if r.count() == 0 {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ClientConnection represents one registered tunnel generation.
//
// The value is stored in Server.tunnels (sync.Map). dataConns and state are
// reference types shared by every copy of the value, which keeps the existing
// white-box test surface (val.(ClientConnection).dataConns) working.
type ClientConnection struct {
	conn          net.Conn // server-side end of the long-lived control connection
	subdomain     string
	dataConns     chan net.Conn // parked, ready-to-use data sockets for this generation
	sessionSecret string        // random per-generation identity presented on data sockets
	sessionID     string        // explicit generation id (same token as sessionSecret)
	epoch         uint64        // monotonic generation number assigned by the server
	state         *sessionState // lifecycle coordination for this generation
}

// sessionDone returns the channel closed when this generation is invalidated,
// or nil when the struct was constructed without lifecycle state (tests that
// seed the map directly). A nil channel simply disables the select case.
func (c ClientConnection) sessionDone() <-chan struct{} {
	if c.state == nil {
		return nil
	}
	return c.state.done
}

// enqueueDataConn parks a verified data socket in the generation queue.
// It returns false when the queue is full or the generation is gone; the
// caller is responsible for closing conn in that case.
func (c ClientConnection) enqueueDataConn(conn net.Conn) bool {
	if c.state != nil {
		c.state.mu.Lock()
		defer c.state.mu.Unlock()
		if c.state.closed {
			return false
		}
	}
	select {
	case c.dataConns <- conn:
		return true
	default:
		return false
	}
}

// invalidate tears down the generation: closes its done signal and every
// queued data connection.
func (c ClientConnection) invalidate() {
	if c.state != nil {
		c.state.invalidate(c.dataConns)
		return
	}
	for {
		select {
		case dc := <-c.dataConns:
			_ = dc.Close()
		default:
			return
		}
	}
}

// NewServer creates a new server.
func NewServer(domain string, controlPort, publicPort int) *Server {
	return &Server{
		domain:            domain, // e.g. localtunnel.me
		controlPort:       controlPort,
		publicPort:        publicPort,
		controlTimeout:    defaultControlTimeout,
		handshakeTimeout:  defaultHandshakeTimeout,
		maxHandshakeBytes: maxHandshakeBytes,
		ready:             make(chan struct{}), // Used by Listeners to signal readiness.
		shutdownCh:        make(chan struct{}),
		shutdownTimeout:   defaultShutdownDrain,
		forwards:          newForwardRegistry(),
	}
}

func (s *Server) WithToken(token string) *Server {
	s.token = strings.TrimSpace(token)
	return s
}

// startControlPlane accepts incoming client connections (registrations and data sockets)
// and dispatches each to handleControlConnection in a separate goroutine.
func (s *Server) startControlPlane() error {
	fmt.Printf("Control plane listening on %s\n", s.controlListener.Addr().String())

	for {
		conn, err := s.controlListener.Accept()
		if err != nil {
			if s.isClosed(err) {
				return nil // Graceful shutdown
			}
			return err
		}
		go s.handleControlConnection(conn)
	}
}

// startPublicServer listens for incoming public http connections from clients.
func (s *Server) startPublicServer() error {
	fmt.Printf("Public server listening on %s\n", s.publicListener.Addr().String())

	// Use Go HTTP server
	return http.Serve(s.publicListener, s)
}

// isClosed checks if the error is due to listener being closed.
func (s *Server) isClosed(err error) bool {
	return errors.Is(err, net.ErrClosed)
}

// isShuttingDown reports whether Stop has begun the shutdown sequence.
func (s *Server) isShuttingDown() bool {
	if s.shutdownCh == nil {
		return false
	}
	select {
	case <-s.shutdownCh:
		return true
	default:
		return false
	}
}

func generateSessionSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// newClientConnection builds a fresh generation record with its own queue and
// lifecycle state. Each registration — including a re-registration of a
// previously released subdomain — gets a distinct identity and queue.
func (s *Server) newClientConnection(conn net.Conn, subdomain, secret string, epoch uint64) ClientConnection {
	return ClientConnection{
		conn:          conn,
		subdomain:     subdomain,
		dataConns:     make(chan net.Conn, defaultDataConnBuffer),
		sessionSecret: secret,
		sessionID:     secret,
		epoch:         epoch,
		state:         newSessionState(),
	}
}

// registerSubdomain reserves a custom or random subdomain for a new client
// generation. It initializes the ClientConnection with a dedicated dataConns
// buffer and registers it in the tunnels map.
func (s *Server) registerSubdomain(conn net.Conn, requested string) (string, string, error) {
	secret, err := generateSessionSecret()
	if err != nil {
		return "", "", err
	}
	epoch := s.epoch.Add(1)

	subdomain := strings.ToLower(strings.TrimSpace(requested))
	if subdomain != "" {
		if err := ValidateSubdomain(subdomain); err != nil {
			return "", "", err
		}

		client := s.newClientConnection(conn, subdomain, secret, epoch)
		if _, loaded := s.tunnels.LoadOrStore(subdomain, client); loaded {
			return "", "", fmt.Errorf("subdomain '%s' is already in use", subdomain)
		}
		return subdomain, secret, nil
	}

	// generate random subdomain, retry 5 times in case of collision

	for range 5 {
		sub, err := GenerateReadableSubdomain()
		if err != nil {
			return "", "", err
		}
		client := s.newClientConnection(conn, sub, secret, epoch)
		if _, loaded := s.tunnels.LoadOrStore(sub, client); !loaded {
			return sub, secret, nil
		}
	}

	return "", "", fmt.Errorf("failed to generate unique subdomain")
}

// releaseSession invalidates a generation and removes its registration.
//
// The map deletion is generation-checked (CompareAndDelete against the exact
// ClientConnection value this handler registered). This is what makes
// re-registration safe: if the same subdomain has already been claimed by a
// newer generation, the old control handler's cleanup must not delete the new
// session. The generation's own queue is always torn down, closing any data
// connections left parked by the old session.
func (s *Server) releaseSession(subdomain string, client ClientConnection) {
	s.tunnels.CompareAndDelete(subdomain, client)
	client.invalidate()
}

// sessionToken extracts the presented generation identity from a data socket
// handshake, accepting the current SessionSecret field and the explicit
// SessionID alias.
func sessionToken(req protocol.TunnelRequest) string {
	if req.SessionSecret != "" {
		return req.SessionSecret
	}
	return req.SessionID
}

// handleControlConnection processes an incoming client socket.
// It handles two distinct connection types:
//  1. Data connection (TypeData): stores the socket in the tenant's dataConns
//     buffer for proxying incoming public HTTP visitors.
//  2. Control connection (default): registers the subdomain, replies with the public URL,
//     and stays open to monitor client lifecycle and detect disconnects.
func (s *Server) handleControlConnection(conn net.Conn) {
	// Shutdown has begun: refuse any new control-plane socket outright.
	if s.isShuttingDown() {
		_ = conn.Close()
		return
	}

	// 1. Read the handshake request
	_ = conn.SetReadDeadline(time.Now().Add(s.handshakeTimeout))
	limitedReader := io.LimitReader(conn, int64(s.maxHandshakeBytes))
	var req protocol.TunnelRequest
	if err := json.NewDecoder(limitedReader).Decode(&req); err != nil {
		conn.Close()
		return
	}

	// reset the read deadline
	_ = conn.SetReadDeadline(time.Time{})

	// Phase 1: Data socket - park in the current generation's buffer and exit
	if req.Type == protocol.TypeData {
		s.handleDataConnection(conn, req)
		return
	}

	if s.token != "" {
		matchedVal := subtle.ConstantTimeCompare([]byte(req.Token), []byte(s.token))
		if matchedVal != 1 {
			errUnauthorizedResp := protocol.TunnelResponse{Error: protocol.ErrUnauthorized}
			_ = json.NewEncoder(conn).Encode(&errUnauthorizedResp)
			conn.Close()
			return
		}
	}

	// Do not register new tunnels once shutdown is underway.
	if s.isShuttingDown() {
		_ = json.NewEncoder(conn).Encode(protocol.TunnelResponse{Error: "server is shutting down"})
		conn.Close()
		return
	}

	// Phase 2: Control socket - register new tunnel generation
	subdomain, sessionSecret, err := s.registerSubdomain(conn, req.Subdomain)
	if err != nil {
		_ = json.NewEncoder(conn).Encode(protocol.TunnelResponse{Error: err.Error()})
		conn.Close()
		return
	}

	val, _ := s.tunnels.Load(subdomain)
	client := val.(ClientConnection)

	// Cleanup when the control connection closes or its heartbeat deadline
	// fires: generation-checked map removal plus queue invalidation.
	defer s.releaseSession(subdomain, client)

	// Shutdown may have started while this registration was in flight (the
	// pre-register check raced Stop's first action). Never admit a generation
	// after shutdown: roll the just-created session back and tell the client.
	if s.isShuttingDown() {
		s.releaseSession(subdomain, client)
		_ = json.NewEncoder(conn).Encode(protocol.TunnelResponse{Error: "server is shutting down"})
		conn.Close()
		return
	}

	// 4. Send Response
	publicURL := fmt.Sprintf("http://%s.%s:%d", subdomain, s.domain, s.publicPort)
	resp := protocol.TunnelResponse{
		Subdomain:      subdomain,
		PublicURL:      publicURL,
		SessionSecret:  sessionSecret,
		SessionID:      sessionSecret,
		MaxConnections: defaultDataConnBuffer,
	}
	if err := json.NewEncoder(conn).Encode(resp); err != nil {
		conn.Close()
		return
	}

	buf := make([]byte, 1024)

	// keeping connection alive to detect disconnects
	// for other cases like ping we try to read again to check
	// that the connection is still alive
	for {
		_ = conn.SetReadDeadline(time.Now().Add(s.controlTimeout))
		_, err = conn.Read(buf)
		if err != nil {
			break
		}
	}

	_ = conn.Close()
}

// handleDataConnection authenticates a TypeData socket against the current
// registration generation and parks it in that generation's queue.
//
// A token belonging to a previous generation (e.g. the secret issued before
// the subdomain was re-registered) never matches the current entry and the
// socket is closed without being queued. A socket that races an invalidation
// is likewise rejected/closed and can never reach a newer generation's queue.
func (s *Server) handleDataConnection(conn net.Conn, req protocol.TunnelRequest) {
	val, ok := s.tunnels.Load(req.Subdomain)
	if !ok {
		conn.Close() // Subdomain not registered, reject
		return
	}

	client := val.(ClientConnection)

	// Verify that this data socket carries the identity of the CURRENT generation.
	provided := sessionToken(req)
	if subtle.ConstantTimeCompare([]byte(provided), []byte(client.sessionSecret)) != 1 {
		conn.Close() // Stale/unknown session identity (old generation or forged)
		return
	}

	// The generation may have been invalidated concurrently (control loss or
	// shutdown sweep) after the map load.
	if client.state.isClosed() || s.isShuttingDown() {
		conn.Close()
		return
	}

	if !client.enqueueDataConn(conn) {
		conn.Close() // Buffer full (10 sockets already waiting) or generation gone
		return
	}
	// Parked in the generation's pool; the handler goroutine exits while the
	// connection stays owned by the queue until a visitor consumes it or the
	// generation is invalidated.
}

// Start runs the server. It blocks until ctx is cancelled or a runtime error
// occurs. On ctx cancellation it performs the coordinated graceful shutdown
// (see Stop) and returns once listeners are closed, waiting visitors have
// been answered with 503, queued sockets have been closed and in-flight
// forwards have either drained naturally or been force-closed.
func (s *Server) Start(ctx context.Context) error {

	// 1. Bind the control listener
	ctrlAddr := fmt.Sprintf(":%d", s.controlPort)
	ctrlLn, err := net.Listen("tcp", ctrlAddr)
	if err != nil {
		return fmt.Errorf("failed to bind control server to port %d: %w", s.controlPort, err)
	}
	s.controlListener = ctrlLn

	// 2. Bind public listener
	pubAddr := fmt.Sprintf(":%d", s.publicPort)
	pubLn, err := net.Listen("tcp", pubAddr)

	if err != nil {
		s.controlListener.Close()
		return fmt.Errorf("failed to bind public server to port %d: %w", s.publicPort, err)
	}
	s.publicListener = pubLn

	// 3. Signal ready
	close(s.ready)

	// 4. Setup error channel to catch startup/runtime errors
	errChan := make(chan error, 2)

	// start control plane
	go func() {
		if err := s.startControlPlane(); err != nil {
			errChan <- err
		}
	}()

	// start public server
	go func() {
		if err := s.startPublicServer(); err != nil {
			errChan <- err
		}
	}()

	// Wait for either error or ctx to be done
	select {
	case err := <-errChan:
		if s.isShuttingDown() {
			// The listener was closed by Stop (e.g. an external Stop call while
			// Start is running): treat the accept-error as graceful shutdown.
			return s.Stop()
		}
		_ = s.Stop()
		return err
	case <-ctx.Done():
		return s.Stop()
	}
}

// ServeHTTP enables the http package to serve the tunnels. It is called by the http.Serve
// and is responsible for forwarding the request to the client connection.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Shutdown already underway: reject new visitors immediately with 503.
	if s.isShuttingDown() {
		http.Error(w, shutdownUnavailableMessage, http.StatusServiceUnavailable)
		return
	}

	// Grab the first available data connection for the current generation.
	subdomain := extractSubdomain(r.Host, s.domain)
	if err := ValidateSubdomain(subdomain); err != nil {
		http.Error(w, "Invalid subdomain", http.StatusBadRequest)
		return
	}

	val, ok := s.tunnels.Load(subdomain)
	if !ok {
		http.Error(w, "502 Bad Gateway", http.StatusBadGateway)
		return
	}
	client := val.(ClientConnection)

	// Block until a data connection for this generation is available, or the
	// wait ends with an explicit HTTP error (503 on shutdown, 502 on generation
	// eviction, 504 on the backstop timeout, or the request context ending).
	dataConn := s.waitForDataConn(w, r, client)
	if dataConn == nil {
		return
	}

	// The wait and a concurrent invalidation/shutdown can race. Re-validate
	// the exact generation that owned the acquired connection before handing
	// it to the visitor: a connection from a torn-down generation must never
	// be forwarded.
	if s.isShuttingDown() {
		_ = dataConn.Close()
		http.Error(w, shutdownUnavailableMessage, http.StatusServiceUnavailable)
		return
	}
	select {
	case <-client.sessionDone():
		_ = dataConn.Close()
		if s.isShuttingDown() {
			http.Error(w, shutdownUnavailableMessage, http.StatusServiceUnavailable)
		} else {
			http.Error(w, sessionGoneMessage, http.StatusBadGateway)
		}
		return
	default:
	}

	defer dataConn.Close()

	// Hijack the underlying TCP connection from net/http.
	//
	// Normally, net/http owns the connection lifecycle and expects us
	// to write an HTTP response using ResponseWriter.
	//
	// By calling Hijack(), we are telling net/http:
	// "Stop managing this connection. Give me the raw TCP socket.
	//  I will handle all reads/writes manually from now on."
	//
	// After this call:
	// - We are no longer in HTTP abstraction land.
	// - net/http will NOT send headers or manage keep-alive.
	//
	// Hijack only works for HTTP/1.x.
	// It does NOT work for HTTP/2.
	hj, ok := w.(http.Hijacker)
	if !ok {
		// we will send internal error to client with code and hide the details
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// Hijack returns:
	// 1) The raw TCP connection
	// 2) The buffered reader/writer (we don't use it)
	// 3) The error
	//
	// We immediately forward the request to the client connection
	visitorConn, _, err := hj.Hijack()
	if err != nil {
		return
	}

	defer visitorConn.Close()

	// Track the pair so shutdown can bound the drain and force-close stuck
	// bidirectional forwards.
	forward := &activeForward{visitor: visitorConn, tunnel: dataConn}
	if s.forwards != nil {
		s.forwards.add(forward)
		defer s.forwards.remove(forward)
	}

	// Write the incoming HTTP request to the tunnel client
	//
	// r.Write() serializes the request back in to HTTP format:
	// METHOD /path HTTP/1.1
	// Headers: ...
	// Body: ...
	//
	// r.Write(dataConn) sends the request to the tunnel client
	// - This re-encodes the parsed request into bytes.
	// - If this fails, the tunnel client will not receive anything.
	// - At this point we are manually forwarding HTTP as raw bytes.
	if err := r.Write(dataConn); err != nil {
		return
	}

	// Stream bidirectionally between the visitor and the laptop tunnel.
	// When either side disconnects, closing the socket immediately unblocks
	// the other routine so neither goroutine or socket hangs open.
	var wg sync.WaitGroup

	wg.Go(func() {
		// Response: Laptop (tunnel) -> Public Visitor
		_, _ = pool.Copy(visitorConn, dataConn)
		_ = visitorConn.Close() // when laptop response finishes, close visitor socket to signal EOF
	})

	wg.Go(func() {
		// Request: Public Visitor -> Laptop (tunnel)
		_, _ = pool.Copy(dataConn, visitorConn)
		_ = dataConn.Close() // when visitor request finishes (or disconnects), close laptop socket to unblock
	})

	wg.Wait()
}

// waitForDataConn blocks until a parked data connection for the client's
// generation is available. On a terminal wait condition it writes the
// appropriate HTTP error response itself and returns nil; the caller must
// stop handling the request when the returned conn is nil.
func (s *Server) waitForDataConn(w http.ResponseWriter, r *http.Request, client ClientConnection) net.Conn {
	s.waitingVisitors.Add(1)
	defer s.waitingVisitors.Add(-1)

	sessionDone := client.sessionDone()

	select {
	case dataConn := <-client.dataConns:
		return dataConn
	case <-s.shutdownCh:
		// Shutdown cancels all queued-visitor waits: explicit 503 now,
		// never the 5s timeout / 504.
		http.Error(w, shutdownUnavailableMessage, http.StatusServiceUnavailable)
		return nil
	case <-sessionDone:
		// The control connection died or the generation was evicted while
		// this visitor was waiting.
		if s.isShuttingDown() {
			http.Error(w, shutdownUnavailableMessage, http.StatusServiceUnavailable)
		} else {
			http.Error(w, sessionGoneMessage, http.StatusBadGateway)
		}
		return nil
	case <-time.After(visitorWaitTimeout):
		http.Error(w, "504 Gateway Timeout", http.StatusGatewayTimeout)
		return nil
	case <-r.Context().Done():
		return nil
	}
}

// WaitingVisitors returns the number of visitor requests currently blocked
// waiting for a data connection.
func (s *Server) WaitingVisitors() int64 {
	return s.waitingVisitors.Load()
}

// extractSubdomain parses the tenant subdomain from the incoming HTTP Host header.
// It returns an empty string if the host is invalid, an IP, or not a subdomain of baseDomain.
func extractSubdomain(host, baseDomain string) string {
	host = strings.ToLower(host)
	baseDomain = strings.ToLower(baseDomain)
	if baseDomain == "" {
		return ""
	}

	// when a request doesn't have a port, we strip it if present.
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}

	// A raw IP is not a domain name and cannot have subdomains
	if net.ParseIP(host) != nil {
		return ""
	}

	suffix := "." + baseDomain // e.g. ".example.com"
	if strings.HasSuffix(host, suffix) {
		return strings.TrimSuffix(host, suffix)
	}

	return ""
}

// Ready returns a channel that is closed when the server is ready.
func (s *Server) Ready() <-chan struct{} {
	return s.ready
}

// Stop gracefully shuts down the server and is safe to call multiple times.
//
// Shutdown ordering:
//   - close shutdownCh first so every visitor blocked waiting for a data
//     connection is cancelled and receives 503 immediately;
//   - close the control and public listeners so no new tunnels or public
//     connections are accepted;
//   - invalidate every registered generation: remove its map entry
//     generation-safely, close its control socket (unblocking the read loop)
//     and close all queued data connections;
//   - wait for in-flight bidirectional forwards up to the drain grace period
//     so healthy streams can finish naturally, then force-close stuck pairs and
//     briefly wait for their copy loops to unwind.
//
// The total bounded wait is well under the required 5s shutdown budget.
func (s *Server) Stop() error {
	s.shutdownOnce.Do(func() {
		if s.shutdownCh == nil {
			s.shutdownCh = make(chan struct{})
		}
		close(s.shutdownCh)
	})

	if s.controlListener != nil {
		_ = s.controlListener.Close()
	}
	if s.publicListener != nil {
		_ = s.publicListener.Close()
	}

	// Tear down every live generation. Range over a snapshot of the map;
	// control handlers may concurrently run their own releaseSession, which
	// is idempotent thanks to CompareAndDelete and the state closed flag.
	s.tunnels.Range(func(key, value any) bool {
		client, ok := value.(ClientConnection)
		if !ok {
			return true
		}
		s.tunnels.CompareAndDelete(key, client)
		if client.conn != nil {
			_ = client.conn.Close() // unblock the control connection's Read loop
		}
		client.invalidate() // close queued data connections and the generation done signal
		return true
	})

	// Drain in-flight forwarding connections, then force-close survivors.
	grace := s.shutdownTimeout
	if grace <= 0 {
		grace = defaultShutdownDrain
	}
	if s.forwards != nil {
		if !s.forwards.waitDrained(grace) {
			s.forwards.forceCloseAll()
			_ = s.forwards.waitDrained(forceCloseSettle)
		}
	}

	return nil
}

// Shutdown is a context-aware alias for Stop. The context is accepted for
// callers that prefer the conventional Shutdown(ctx) shape; the coordinated
// drain is bounded by the server's configured shutdown timeout so Start still
// returns within the 5s budget.
func (s *Server) Shutdown(_ context.Context) error {
	return s.Stop()
}

// ControlAddr returns the address of the control plane.
func (s *Server) ControlAddr() string {
	if s.controlListener == nil {
		return ""
	}
	return s.controlListener.Addr().String()
}

// PublicAddr returns the address of the public HTTP listener. It is empty
// until Start has bound the public port.
func (s *Server) PublicAddr() string {
	if s.publicListener == nil {
		return ""
	}
	return s.publicListener.Addr().String()
}

// SetControlTimeout sets the read deadline for the control connection.
func (s *Server) SetControlTimeout(d time.Duration) {
	s.controlTimeout = d
}

// SetHandshakeTimeout sets the handshake timeout.
func (s *Server) SetHandshakeTimeout(d time.Duration) {
	s.handshakeTimeout = d
}

// SetShutdownTimeout sets the grace period granted to in-flight forwarding
// connections during shutdown before they are force-closed. Values <= 0 are
// ignored. The default (2s) keeps Start's return comfortably inside the 5s
// shutdown budget.
func (s *Server) SetShutdownTimeout(d time.Duration) {
	if d > 0 {
		s.shutdownTimeout = d
	}
}
