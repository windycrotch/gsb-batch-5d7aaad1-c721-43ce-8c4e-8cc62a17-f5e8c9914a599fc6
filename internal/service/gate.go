package service

import "sync"

// SubmitGate coordinates admission of task submissions with process shutdown.
//
// Enter is called at the start of every submission. While the process is
// healthy it tracks in-flight submissions with a WaitGroup; once Close is
// called (on the shutdown signal), new submissions are rejected and the
// caller can report "not delivered". In-flight submissions are allowed to run
// to completion; Wait lets the shutdown sequence drain them before releasing
// the queue client.
type SubmitGate struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

// NewSubmitGate creates an open gate.
func NewSubmitGate() *SubmitGate {
	return &SubmitGate{}
}

// Enter registers an in-flight submission. It returns false after Close has
// been called; the caller must not proceed with delivery in that case.
func (g *SubmitGate) Enter() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.wg.Add(1)
	return true
}

// Leave marks a tracked submission as finished.
func (g *SubmitGate) Leave() {
	if g == nil {
		return
	}
	g.wg.Done()
}

// Close marks the gate closed so subsequent Enter calls fail. It does not wait
// for in-flight submissions; call Wait for drainage.
func (g *SubmitGate) Close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
}

// Wait blocks until all submissions admitted before Close have left.
func (g *SubmitGate) Wait() {
	if g == nil {
		return
	}
	g.wg.Wait()
}

// Closed reports whether the gate is closed.
func (g *SubmitGate) Closed() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closed
}
