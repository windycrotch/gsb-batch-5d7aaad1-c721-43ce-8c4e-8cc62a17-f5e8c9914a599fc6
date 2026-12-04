package launcher

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"imece/internal/node"
)

// A worker is a second node of the same network on this machine. A node never
// takes the tasks it gives out, so a machine that gives work and also does
// some needs one: the worker takes tasks from the node (and from the other
// members) like any other member, and the app's agent (agent.go) does them.
// The launcher runs it beside the node, in a folder next to the node's:
// <node folder>-worker.

// WorkerDir is the folder of the worker of the node in dir.
func WorkerDir(dir string) string { return filepath.Clean(dir) + "-worker" }

// WorkerState is what the page shows of the worker.
type WorkerState struct {
	Dir       string `json:"dir"`
	Network   string `json:"network"`
	Running   bool   `json:"running"`   // this launcher runs it
	Elsewhere bool   `json:"elsewhere"` // another process runs it
	LastError string `json:"last_error,omitempty"`
}

// workerState is nil when the node has no worker.
func (s *Server) workerState() *WorkerState {
	dir := WorkerDir(s.nodeDir())
	sec, err := node.ReadSecret(dir)
	if err != nil {
		return nil
	}
	ws := &WorkerState{Dir: dir, Network: sec.NetworkID()}
	s.mu.Lock()
	ws.Running = s.wCancel != nil
	ws.LastError = s.wErr
	s.mu.Unlock()
	ws.Elsewhere = !ws.Running && node.Running(dir)
	return ws
}

// beginWorker starts the worker in this process, as begin does the node.
func (s *Server) beginWorker() (ready, done <-chan struct{}, code int, msg string) {
	s.mu.Lock()
	dir := WorkerDir(s.dir)
	if _, err := node.ReadSecret(dir); err != nil {
		s.mu.Unlock()
		return nil, nil, http.StatusConflict, "this machine has no worker; add one on the Join page"
	}
	if s.wCancel != nil {
		s.mu.Unlock()
		return nil, nil, http.StatusConflict, "the worker is already running"
	}
	if node.Running(dir) {
		s.mu.Unlock()
		return nil, nil, http.StatusConflict, "another process already runs the worker; stop it first"
	}
	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	readyCh := make(chan struct{})
	var once sync.Once
	s.wCancel, s.wDone, s.wErr = cancel, doneCh, ""
	s.mu.Unlock()

	go func() {
		// Port 0: the node has the local API port; the worker takes a free one.
		err := s.opt.Run(ctx, dir, 0, func(http.Handler) { once.Do(func() { close(readyCh) }) })
		s.mu.Lock()
		s.wCancel = nil
		if err != nil && ctx.Err() == nil {
			s.wErr = err.Error()
		}
		s.mu.Unlock()
		cancel()
		close(doneCh)
	}()
	return readyCh, doneCh, 0, ""
}

// stopWorker ends the worker this launcher runs and waits for it to finish.
func (s *Server) stopWorker() bool {
	s.mu.Lock()
	cancel, done := s.wCancel, s.wDone
	s.mu.Unlock()
	if cancel == nil {
		return true
	}
	cancel()
	select {
	case <-done:
		return true
	case <-time.After(stopTimeout):
		return false
	}
}

// waitStarted answers a start request once the node or worker is ready, has
// stopped, or took too long.
func (s *Server) waitStarted(w http.ResponseWriter, ready, done <-chan struct{}, lastErr func() string, stop func() bool) {
	select {
	case <-ready:
		writeJSON(w, http.StatusOK, s.state())
	case <-done:
		msg := lastErr()
		if msg == "" {
			msg = "it stopped at once"
		}
		writeError(w, http.StatusInternalServerError, msg)
	case <-time.After(startTimeout):
		stop()
		writeError(w, http.StatusGatewayTimeout, "it did not start in time")
	}
}

func (s *Server) workerErr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wErr
}

// handleWorker adds the worker: a node in the node's network, made from the
// node's own secret (the page never sends it), and starts it.
func (s *Server) handleWorker(w http.ResponseWriter, r *http.Request) {
	var b setupBody
	if err := decode(r, &b); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	secret, err := node.ReadSecret(s.nodeDir())
	if err != nil {
		writeError(w, http.StatusConflict, "make a network or join one first")
		return
	}
	if strings.TrimSpace(b.Name) == "" {
		b.Name = s.opt.DefName + "-worker"
	}
	b.Port = 0 // the node has the usual port
	setup, err := b.setup()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	dir := WorkerDir(s.nodeDir())
	if _, err := node.ReadSecret(dir); err == nil {
		writeError(w, http.StatusConflict, "this machine already has a worker")
		return
	}
	if err := node.Join(dir, setup, secret); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.handleWorkerStart(w, r)
}

func (s *Server) handleWorkerStart(w http.ResponseWriter, _ *http.Request) {
	ready, done, code, msg := s.beginWorker()
	if code != 0 {
		writeError(w, code, msg)
		return
	}
	s.waitStarted(w, ready, done, s.workerErr, s.stopWorker)
}

func (s *Server) handleWorkerStop(w http.ResponseWriter, _ *http.Request) {
	if !s.stopAgentFor(WorkerDir(s.nodeDir())) || !s.stopWorker() {
		writeError(w, http.StatusGatewayTimeout, "the worker is still shutting down")
		return
	}
	writeJSON(w, http.StatusOK, s.state())
}

// handleWorkerDelete deletes the worker: its key and the tasks it took.
func (s *Server) handleWorkerDelete(w http.ResponseWriter, _ *http.Request) {
	ws := s.workerState()
	if ws == nil {
		writeError(w, http.StatusConflict, "this machine has no worker")
		return
	}
	if ws.Running || ws.Elsewhere {
		writeError(w, http.StatusConflict, "stop the worker before deleting it")
		return
	}
	if err := node.Remove(ws.Dir, keepOnDelete...); err != nil {
		writeError(w, changeCode(err), err.Error())
		return
	}
	s.mu.Lock()
	s.wErr = ""
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, s.state())
}
