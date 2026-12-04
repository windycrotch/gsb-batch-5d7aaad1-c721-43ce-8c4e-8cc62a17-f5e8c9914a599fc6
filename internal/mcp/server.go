// Package mcp is a Model Context Protocol server, over stdio (Serve) or over
// HTTP (HTTP, a Streamable HTTP endpoint without streaming). It speaks
// JSON-RPC 2.0 and forwards every tool call to the node's local API; it holds
// no state of its own beyond what one client has been shown.
//
// Two protocol eras are served. A client that opens with initialize gets the
// session-based handshake of the 2025 revisions. A client whose requests
// carry the protocol version in _meta (revision 2026-07-28) gets stateless
// service and may probe with server/discover.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"

	"imece/internal/localapi"
)

// Protocol versions served.
const (
	ModernVersion = "2026-07-28"
	metaVersion   = "io.modelcontextprotocol/protocolVersion"
	metaServer    = "io.modelcontextprotocol/serverInfo"
)

// LegacyVersions are the handshake-based revisions, newest first.
var LegacyVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// JSON-RPC error codes.
const (
	codeParse             = -32700
	codeInvalidRequest    = -32600
	codeMethodNotFound    = -32601
	codeInvalidParams     = -32602
	codeInternal          = -32603
	codeUnsupportedVerson = -32022
)

// The texts for the agent (instructions, prompts) are in prompts/ (texts.go).

// Server answers MCP requests by calling a node's local API.
type Server struct {
	api     *localapi.Client
	version string
	tools   []tool
	// startCmd is the shell command that starts the node; empty if unknown.
	startCmd string
	// waitCmd is the shell command that waits for news; empty if unknown.
	waitCmd string
	// notRunning, if set, is what a tool says when the node is down, in place
	// of the text that tells the agent to start it (the app runs the node).
	notRunningText string
	// agentFiles are the files imece agent may have written, each with the
	// command that writes it again (see SetAgentFiles).
	agentFiles map[string]string
	// texts gives the instructions and prompts (see SetTextsDir).
	texts Texts
	// shown holds the results imece_results has already given in full, so a
	// waiting call returns only for something new.
	shownMu sync.Mutex
	shown   map[string]bool

	out      sync.Mutex
	w        io.Writer
	mu       sync.Mutex
	inflight map[string]context.CancelFunc
}

// New builds a server; version is the imece version reported to clients.
func New(api *localapi.Client, version string) *Server {
	s := &Server{api: api, version: version, inflight: map[string]context.CancelFunc{}, shown: map[string]bool{}}
	s.tools = s.registry()
	return s
}

// SetStartCommand sets the shell command (imece node ...) that a tool's error
// tells an agent to run when the node is not running.
func (s *Server) SetStartCommand(cmd string) { s.startCmd = cmd }

// SetWaitCommand sets the shell command (imece wait ...) that imece_results
// offers for a wait in the background; "" offers none.
func (s *Server) SetWaitCommand(cmd string) { s.waitCmd = cmd }

// SetTextsDir sets the directory of the files that replace the built-in
// texts (see Texts); "" uses only the built-in ones.
func (s *Server) SetTextsDir(dir string) { s.texts = Texts{Dir: dir} }

// SetNotRunning replaces the text a tool answers with while the node is down.
func (s *Server) SetNotRunning(text string) { s.notRunningText = text }

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Serve reads requests from r and writes answers to w until r ends or ctx is
// cancelled. Requests run concurrently, since imece_results may wait for a long
// time while the client pings or cancels.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	s.w = w
	var wg sync.WaitGroup
	defer wg.Wait()
	br := bufio.NewReaderSize(r, 1<<16)
	for ctx.Err() == nil {
		line, err := br.ReadBytes('\n')
		if len(bytesTrim(line)) > 0 {
			s.dispatch(ctx, &wg, line)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
	return nil
}

func bytesTrim(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r' || b[len(b)-1] == ' ') {
		b = b[:len(b)-1]
	}
	return b
}

func (s *Server) dispatch(ctx context.Context, wg *sync.WaitGroup, line []byte) {
	var m message
	if err := json.Unmarshal(line, &m); err != nil {
		s.send(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{codeParse, "parse error", nil}})
		return
	}
	if m.JSONRPC != "2.0" || (m.Method == "" && len(m.ID) == 0) {
		s.send(response{JSONRPC: "2.0", ID: nullID(m.ID), Error: &rpcError{codeInvalidRequest, "invalid request", nil}})
		return
	}
	if m.Method == "" { // a response to a request of ours: the server sends none
		return
	}
	if len(m.ID) == 0 {
		s.notification(m)
		return
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if resp, ok := s.run(ctx, m); ok {
			s.send(resp)
		}
	}()
}

// run answers one request. ok is false when the client cancelled it: no
// answer is due then.
func (s *Server) run(ctx context.Context, m message) (resp response, ok bool) {
	key := string(m.ID)
	rctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.inflight[key] = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.inflight, key)
		s.mu.Unlock()
		cancel()
	}()
	res, rerr := s.handle(rctx, m)
	if rctx.Err() != nil && ctx.Err() == nil {
		return response{}, false
	}
	return response{JSONRPC: "2.0", ID: m.ID, Result: res, Error: rerr}, true
}

func nullID(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}
	return id
}

// notification handles the notifications that matter; the rest are ignored.
func (s *Server) notification(m message) {
	if m.Method != "notifications/cancelled" {
		return
	}
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if json.Unmarshal(m.Params, &p) != nil {
		return
	}
	s.mu.Lock()
	cancel := s.inflight[string(p.RequestID)]
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Server) send(r response) {
	raw, err := json.Marshal(r)
	if err != nil {
		raw, _ = json.Marshal(response{JSONRPC: "2.0", ID: nullID(r.ID), Error: &rpcError{codeInternal, err.Error(), nil}})
	}
	s.out.Lock()
	defer s.out.Unlock()
	_, _ = s.w.Write(append(raw, '\n'))
}
