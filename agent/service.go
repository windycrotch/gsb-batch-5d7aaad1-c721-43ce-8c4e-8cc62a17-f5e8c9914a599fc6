package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tweag/credential-helper/agent/internal/lockfile"
	"github.com/tweag/credential-helper/agent/locate"
	"github.com/tweag/credential-helper/api"
	"github.com/tweag/credential-helper/logging"
)

type CachingAgent struct {
	cache           api.Cache
	lis             net.Listener
	lockFile        lockfile.Lockfile
	socketPath      string
	shutdownChan    chan struct{}
	shutdownStarted atomic.Bool
	idleTimeout     time.Duration
	pruneInterval   time.Duration
	lastActivity    atomic.Int64
	wg              sync.WaitGroup

	connRegistryMu sync.Mutex
	conns          map[net.Conn]*connState
}

// connState tracks a single client connection so that shutdown can
// distinguish connections with an in-flight request (which must receive
// their response) from idle keep-alive connections (which are closed).
type connState struct {
	conn   net.Conn
	mu     sync.Mutex
	busy   bool
	closed bool
}

// markBusy marks the connection as actively handling a request.
// It reports false if the connection has already been closed by shutdown,
// in which case the handler must not use the connection anymore.
func (cs *connState) markBusy() bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.closed {
		return false
	}
	cs.busy = true
	return true
}

func (cs *connState) markIdle() {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.busy = false
}

// closeIfIdle closes the connection unless a request is currently being
// handled on it. Busy connections are left alone; their handler exits
// after sending the in-flight response.
func (cs *connState) closeIfIdle() {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if !cs.busy && !cs.closed {
		cs.closed = true
		_ = cs.conn.Close()
	}
}

func NewCachingAgent(socketPath string, agentLockPath string, cache api.Cache, idleTimeout time.Duration, pruneInterval time.Duration) (*CachingAgent, func() error, error) {
	hardenAgentProcess()

	_ = os.MkdirAll(filepath.Dir(agentLockPath), 0o755)
	agentLock, err := lockfile.New(agentLockPath)
	if err != nil {
		return nil, func() error { return nil }, err
	}

	if !strings.HasPrefix(socketPath, "@") {
		socketDir := filepath.Dir(socketPath)
		_ = os.MkdirAll(socketDir, 0o755)
		if err := hardenSocketDir(socketDir); err != nil {
			_ = agentLock.Close()
			return nil, func() error { return nil }, err
		}
	}

	// delete the socket file if it already exists from a previous, dead agent
	if !strings.HasPrefix(socketPath, "@") {
		_ = os.Remove(socketPath)
	}

	logging.Debugf("agent %v listening on %s in %s", os.Getpid(), socketPath, locate.Workdir())
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		_ = agentLock.Close()
		return nil, func() error { return nil }, err
	}
	agent := &CachingAgent{
		cache:         cache,
		lis:           listener,
		lockFile:      agentLock,
		socketPath:    socketPath,
		shutdownChan:  make(chan struct{}),
		idleTimeout:   idleTimeout,
		pruneInterval: pruneInterval,
		conns:         make(map[net.Conn]*connState),
	}
	return agent, agent.cleanup, nil
}

func (a *CachingAgent) Serve(ctx context.Context) error {
	var acceptErr error

	defer func() {
		// TODO: perform error handling including acceptErr and anything that happens in handleConn
		if acceptErr != nil && !errors.Is(acceptErr, net.ErrClosed) && !a.shutdownStarted.Load() {
			logging.Errorf("failed to accept connection: %v\n", acceptErr)
		}
	}()
	// The defers below run in reverse order of registration:
	// first stop the accept loop and close idle connections (in-flight
	// requests are allowed to finish and send their response), then close
	// the listener, and finally wait for all goroutines to finish.
	defer a.wg.Wait()
	defer a.lis.Close()
	defer a.closeIdleConns()
	serveDone := make(chan struct{})
	defer close(serveDone)

	a.lastActivity.Store(time.Now().UnixNano())

	acceptChan := make(chan net.Conn)
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		// TODO: error handling
		acceptErr = acceptLoop(a.lis, acceptChan, serveDone)
	}()

	// use a negative idleTimeout value to disable the idle timeout
	if a.idleTimeout >= 0 {
		a.wg.Add(1)
		go a.idleTimeoutLoop()
	}

	// use a negative pruneInterval value to disable scheduled pruning
	if a.pruneInterval >= 0 {
		a.wg.Add(1)
		go a.pruneLoop(ctx)
	}

	for {
		select {
		case <-ctx.Done():
			a.initiateShutdown()
			return ctx.Err()
		case <-a.shutdownChan:
			return nil
		case conn, ok := <-acceptChan:
			if !ok {
				a.initiateShutdown()
				return nil
			}
			a.wg.Add(1)
			go func() {
				defer a.wg.Done()
				a.handleConn(ctx, conn)
			}()
		}
	}
}

// idleTimeoutLoop shuts the agent down once no request has been handled
// for idleTimeout. Activity is tracked via lastActivity instead of resetting
// a shared timer, which keeps this loop race-free with request handlers.
func (a *CachingAgent) idleTimeoutLoop() {
	defer a.wg.Done()
	timer := time.NewTimer(a.idleTimeout)
	defer timer.Stop()
	for {
		select {
		case <-a.shutdownChan:
			return
		case <-timer.C:
			idleFor := time.Since(time.Unix(0, a.lastActivity.Load()))
			if idleFor >= a.idleTimeout {
				logging.Debugf("agent shutting down after idle timeout of %v reached", a.idleTimeout)
				a.initiateShutdown()
				return
			}
			timer.Reset(a.idleTimeout - idleFor)
		}
	}
}

func (a *CachingAgent) pruneLoop(ctx context.Context) {
	defer a.wg.Done()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-a.shutdownChan:
			return
		case <-timer.C:
			logging.Debugf("pruning the cache")
			if err := a.cache.Prune(ctx); err != nil {
				logging.Errorf("scheduled cache prune: %v\n", err)
			}
			timer.Reset(a.pruneInterval)
		}
	}
}

func (a *CachingAgent) registerConn(conn net.Conn) *connState {
	cs := &connState{conn: conn}
	a.connRegistryMu.Lock()
	defer a.connRegistryMu.Unlock()
	if a.conns == nil {
		a.conns = make(map[net.Conn]*connState)
	}
	a.conns[conn] = cs
	return cs
}

func (a *CachingAgent) unregisterConn(cs *connState) {
	a.connRegistryMu.Lock()
	defer a.connRegistryMu.Unlock()
	delete(a.conns, cs.conn)
}

// closeIdleConns closes all connections that are not currently handling a
// request. This unblocks handlers waiting in Decode so that shutdown can
// complete instead of hanging on idle keep-alive connections.
func (a *CachingAgent) closeIdleConns() {
	a.connRegistryMu.Lock()
	conns := make([]*connState, 0, len(a.conns))
	for _, cs := range a.conns {
		conns = append(conns, cs)
	}
	a.connRegistryMu.Unlock()
	for _, cs := range conns {
		cs.closeIfIdle()
	}
}

func (a *CachingAgent) handleConn(ctx context.Context, conn net.Conn) {
	logging.Debugf("handling connection")
	defer logging.Debugf("done handling connection")
	cs := a.registerConn(conn)
	defer a.unregisterConn(cs)
	defer conn.Close()
	req := api.AgentRequest{}

	reader := json.NewDecoder(conn)

	for {
		// Once shutdown started, no new requests are read from this
		// connection. A request that is already being handled still
		// receives its response before the handler returns.
		if a.shutdownStarted.Load() {
			return
		}
		err := reader.Decode(&req)
		if err != nil {
			if errors.Is(err, io.EOF) {
				logging.Errorf("connection is closed")
				return
			} else {
				logging.Errorf("failed to decode request: %v\n", err)
			}
			if err := json.NewEncoder(conn).Encode(api.AgentResponse{Status: api.AgentResponseError, Payload: []byte("\"invalid json in request\"")}); err != nil {
				logging.Errorf("failed to encode response: %v\n", err)
			}
			return
		}
		if !cs.markBusy() {
			// the connection was closed by shutdown while a request arrived
			return
		}
		// record activity for the idle timeout
		// allows for correct keepalive when using long-living connections
		a.lastActivity.Store(time.Now().UnixNano())
		logging.Debugf("received request with method: %q\n", req.Method)

		var resp api.AgentResponse
		var respErr error
		switch req.Method {
		case api.AgentRequestRetrieve:
			resp, respErr = a.handleRetrieve(ctx, req)
		case api.AgentRequestStore:
			resp, respErr = a.handleStore(ctx, req)
		case api.AgentRequestPrune:
			resp, respErr = a.handlePrune(ctx)
		case api.AgentRequestShutdown:
			resp, respErr = a.handleShutdown()
		default:
			logging.Errorf("unknown method: %s\n", req.Method)
			resp = api.AgentResponse{Status: api.AgentResponseError, Payload: []byte("\"unknown method\"")}
		}

		if respErr != nil {
			logging.Errorf("failed to handle request: %v\n", respErr)
			rawError, err := json.Marshal(respErr.Error())
			if err != nil {
				rawError = []byte("\"unknown error\"")
			}
			resp = api.AgentResponse{Status: api.AgentResponseError, Payload: rawError}
		}

		logging.Debugf("sending response with status: %q\n", resp.Status)
		if err := json.NewEncoder(conn).Encode(resp); err != nil {
			logging.Errorf("failed to encode response: %v\n", err)
		}
		cs.markIdle()
	}
}

func (a *CachingAgent) handleRetrieve(ctx context.Context, req api.AgentRequest) (api.AgentResponse, error) {
	var cacheKey string
	if err := json.Unmarshal(req.Payload, &cacheKey); err != nil {
		return api.AgentResponse{}, fmt.Errorf("retrieve: failed to unmarshal cache key from request: %w", err)
	}

	resp, err := a.cache.Retrieve(ctx, cacheKey)
	// check for api.CacheMiss and return status accordingly
	if err != nil {
		if errors.Is(err, api.CacheMiss) {
			return api.AgentResponse{Status: api.AgentResponseCacheMiss}, nil
		}
		return api.AgentResponse{}, err
	}

	rawPayload, err := json.Marshal(resp)
	if err != nil {
		return api.AgentResponse{}, fmt.Errorf("retrieve: failed to marshal cache value: %w", err)
	}

	return api.AgentResponse{Status: api.AgentResponseOK, Payload: rawPayload}, nil
}

func (a *CachingAgent) handleStore(ctx context.Context, req api.AgentRequest) (api.AgentResponse, error) {
	var cachableResp api.CachableGetCredentialsResponse
	if err := json.Unmarshal(req.Payload, &cachableResp); err != nil {
		return api.AgentResponse{}, fmt.Errorf("store: failed to unmarshal cache value from request: %w", err)
	}

	err := a.cache.Store(ctx, cachableResp)
	if err != nil {
		return api.AgentResponse{}, err
	}

	return api.AgentResponse{Status: api.AgentResponseOK}, nil
}

func (a *CachingAgent) handlePrune(ctx context.Context) (api.AgentResponse, error) {
	err := a.cache.Prune(ctx)
	if err != nil {
		return api.AgentResponse{}, err
	}
	return api.AgentResponse{Status: api.AgentResponseOK}, nil
}

func (a *CachingAgent) handleShutdown() (api.AgentResponse, error) {
	logging.Debugf("shutdown requested")
	a.initiateShutdown()
	return api.AgentResponse{Status: api.AgentResponseOK}, nil
}

// initiateShutdown starts the shutdown of the agent exactly once. It is safe
// to call from request handlers, the idle timeout loop, and tests.
func (a *CachingAgent) initiateShutdown() {
	if !a.shutdownStarted.CompareAndSwap(false, true) {
		logging.Debugf("shutdown already started")
		return
	}
	logging.Basicf("shutting down")
	close(a.shutdownChan)
}

func (a *CachingAgent) cleanup() error {
	// This function must be called after Serve returns
	// to ensure that all resources are cleaned up.
	a.wg.Wait()
	logging.Debugf("cleaning up")
	var errs []error
	// remove the socket file so that the next agent can bind to it
	if len(a.socketPath) > 0 && !strings.HasPrefix(a.socketPath, "@") {
		if err := os.Remove(a.socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("removing socket file: %w", err))
		}
	}
	// release the lock file so that the next agent can acquire it
	if err := a.lockFile.Close(); err != nil {
		errs = append(errs, fmt.Errorf("closing agent lock file: %w", err))
	}
	return errors.Join(errs...)
}

func acceptLoop(lis net.Listener, out chan<- net.Conn, done <-chan struct{}) error {
	for {
		conn, err := lis.Accept()
		if err != nil {
			return err
		}
		select {
		case out <- conn:
		case <-done:
			_ = conn.Close()
			return nil
		}
	}
}
