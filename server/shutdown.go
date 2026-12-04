package server

import (
	"context"
	"log/slog"
	"sync"

	"github.com/hoangNguyenDev3/kache/store"
)

// activeTracker counts commands currently being dispatched on TCP
// connections. Shutdown uses it to wait for in-flight requests to finish and
// their replies to be flushed before connections are closed.
type activeTracker struct {
	mu     sync.Mutex
	cond   *sync.Cond
	active int
	closed bool
}

func newActiveTracker() *activeTracker {
	t := &activeTracker{}
	t.cond = sync.NewCond(&t.mu)
	return t
}

// enter registers the start of a command dispatch. It returns false once
// shutdown has begun closing the gate; the caller should stop processing.
func (t *activeTracker) enter() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.active++
	return true
}

// leave marks a command dispatch as finished.
func (t *activeTracker) leave() {
	t.mu.Lock()
	if t.active > 0 {
		t.active--
	}
	if t.active == 0 {
		t.cond.Broadcast()
	}
	t.mu.Unlock()
}

// close gates new dispatches and wakes any waiter.
func (t *activeTracker) close() {
	t.mu.Lock()
	t.closed = true
	t.cond.Broadcast()
	t.mu.Unlock()
}

// wait blocks until all dispatched commands have left or ctx is canceled.
// It returns true when the drain completed.
func (t *activeTracker) wait(ctx context.Context) bool {
	done := make(chan struct{})
	go func() {
		t.mu.Lock()
		for t.active > 0 {
			t.cond.Wait()
		}
		t.mu.Unlock()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// GracefulShutdown implements the required stop ordering for the whole
// service:
//
//  1. Both network entries stop accepting new connections (TCP listener is
//     closed immediately; HTTP Server.Shutdown closes its listener). New
//     connection attempts are refused.
//  2. In-flight requests are allowed to complete and write their replies,
//     bounded by ctx. TCP then closes remaining (idle/subscribed) connections
//     and waits for handler goroutines to exit; HTTP drains via net/http.
//  3. Only after the traffic drain does the store close its persistence
//     handles (waiting for any AOF rewrite, then flushing/fsyncing the AOF).
//
// The final RDB snapshot is saved by the caller after this function returns.
func GracefulShutdown(ctx context.Context, tcpSrv *TCPServer, httpSrv *HTTPServer, st *store.Store) error {
	var wg sync.WaitGroup
	var tcpErr, httpErr error

	wg.Add(2)
	go func() {
		defer wg.Done()
		if tcpSrv != nil {
			if err := tcpSrv.Shutdown(ctx); err != nil {
				tcpErr = err
				slog.Warn("tcp server shutdown error", "error", err, "component", "tcp")
			}
		}
	}()
	go func() {
		defer wg.Done()
		if httpSrv != nil {
			if err := httpSrv.Shutdown(ctx); err != nil {
				httpErr = err
				slog.Warn("http server shutdown error", "error", err, "component", "http")
			}
		}
	}()
	wg.Wait()

	// Persistence is closed last, once no request can still mutate the store
	// or append to the AOF.
	if st != nil {
		if err := st.ClosePersistence(); err != nil {
			slog.Error("failed to close persistence during shutdown", "error", err, "component", "persistence")
		}
	}

	if tcpErr != nil {
		return tcpErr
	}
	return httpErr
}
