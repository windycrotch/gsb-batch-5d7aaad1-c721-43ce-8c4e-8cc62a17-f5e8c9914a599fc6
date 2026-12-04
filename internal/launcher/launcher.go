// Package launcher is the small local web UI that sets a node up and runs it
// without a terminal: make a network, join one with its secret, start and stop
// the node, show or change the secret. It runs the node in its own process and,
// while the node runs, serves the node's dashboard (/dashboard) and the node's
// local API (under /local/v1) on its own port, so there is one page, one port
// and one token.
//
// The token is kept in the address of the page it opens and in launcher.json
// (this user only), so opening the app again finds it. It is what lets the
// page show the network secret, which the node's own local API and the MCP
// server never do. The page of the dashboard shares that token: it renders
// text from other nodes as text nodes only, under a strict Content Security
// Policy (see assets_test.go).
package launcher

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"imece/internal/agentrun"
	"imece/internal/localapi"
	"imece/internal/mcp"
	"imece/internal/node"
	"imece/internal/p2p"
)

//go:embed assets
var assets embed.FS

// Prefix is the path of the launcher's JSON API.
const Prefix = "/launcher/v1"

const (
	maxBody      = 64 << 10
	startTimeout = 20 * time.Second
	stopTimeout  = 15 * time.Second
)

// RunFunc runs the node in dir until ctx ends. It calls ready once the node's
// local API listens, with the handler of that API (no token check; the
// launcher adds its own), and returns the error that ended the node, if any.
type RunFunc func(ctx context.Context, dir string, localPort int, ready func(api http.Handler)) error

// DefaultPort is the port the launcher tries first, so the page has an address
// to remember. When it is taken (another launcher, another program) it uses a
// free port instead.
const DefaultPort = 7810

// Options configure a Server.
type Options struct {
	Port      int          // port on 127.0.0.1 to try first; 0 picks a free one
	MCP       http.Handler // served at /mcp under the MCP token (MCPToken); nil means no MCP endpoint
	Dir       string       // the node directory
	Run       RunFunc      // runs the node (cmd/imece passes runNode)
	LocalPort int          // port of the node's local API (0 picks one)
	DefName   string       // the name offered for a new node

	// RecentFile remembers the node folders the page was pointed at (JSON); empty keeps none.
	RecentFile string

	// Texts gives the agent's prompt.
	Texts mcp.Texts
}

// Server is the launcher.
type Server struct {
	opt      Options
	token    string
	mcpToken string
	ln       net.Listener
	hosts    map[string]bool

	mu      sync.Mutex
	dir     string             // the node folder the page works on; starts as opt.Dir
	cancel  context.CancelFunc // not nil while this process runs the node
	api     http.Handler       // the node's local API while this process runs it
	done    chan struct{}      // closed when the node's goroutine has ended
	lastErr string

	// the worker (worker.go), run like the node
	wCancel context.CancelFunc
	wDone   chan struct{}
	wErr    string

	// the agent (agent.go)
	agent *agentrun.Runner
}

// New binds 127.0.0.1 on opt.Port, or on a free port when that is 0 or taken,
// and makes the token.
func New(opt Options) (*Server, error) {
	var ln net.Listener
	var err error
	if opt.Port > 0 {
		ln, err = net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(opt.Port)))
	}
	if ln == nil {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		return nil, err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		ln.Close()
		return nil, err
	}
	addr := ln.Addr().String()
	_, p, _ := net.SplitHostPort(addr)
	s := &Server{
		opt: opt, dir: opt.Dir, ln: ln, token: hex.EncodeToString(raw[:]),
		hosts: map[string]bool{addr: true, "localhost:" + p: true},
		agent: agentrun.New(),
	}
	if opt.MCP != nil {
		if s.mcpToken, err = MCPToken(opt.Dir); err != nil {
			ln.Close()
			return nil, err
		}
	}
	if err := s.writeInfo(); err != nil {
		ln.Close()
		return nil, err
	}
	return s, nil
}

// URL is the address to open in the browser, with the token.
func (s *Server) URL() string { return s.info().URL() }

// Serve answers requests until ctx ends, then stops the node it started and
// removes launcher.json.
func (s *Server) Serve(ctx context.Context) error {
	defer s.removeInfo()
	srv := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		s.stopAgent()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() { defer wg.Done(); s.stopWorker() }()
		s.stopNode()
		wg.Wait()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if srv.Shutdown(sctx) != nil {
			_ = srv.Close()
		}
	}()
	err := srv.Serve(s.ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()
	api := map[string]http.HandlerFunc{
		"GET /state":       s.handleState,
		"POST /init":       s.handleInit,
		"POST /join":       s.handleJoin,
		"POST /start":      s.handleStart,
		"POST /stop":       s.handleStop,
		"GET /secret":      s.handleSecret,
		"POST /secret/new": s.handleSecretNew,
		"POST /secret/set": s.handleSecretSet,
		"POST /delete":     s.handleDelete,
		"POST /dir":        s.handleDir,

		"POST /worker":        s.handleWorker,
		"POST /worker/start":  s.handleWorkerStart,
		"POST /worker/stop":   s.handleWorkerStop,
		"POST /worker/delete": s.handleWorkerDelete,

		"POST /agent/start": s.handleAgentStart,
		"POST /agent/stop":  s.handleAgentStop,
		"GET /agent/log":    s.handleAgentLog,
	}
	// The node's local API, for the dashboard. Its handlers limit their own
	// bodies (up to 4 MB), so no 64 KB cap here.
	mux.Handle(localapi.Prefix+"/", s.tokenOnly(http.HandlerFunc(s.handleLocal)))
	if s.opt.MCP != nil {
		// For agents, under a token of their own: it opens this path only.
		mux.Handle("/mcp", s.mcpGuard(s.opt.MCP))
	}
	for pat, h := range api {
		method, path, _ := strings.Cut(pat, " ")
		mux.Handle(method+" "+Prefix+path, s.tokenGuard(h))
	}
	mux.Handle("/", staticHandler())
	return s.hostGuard(mux)
}

// ---------- guards ----------

func (s *Server) hostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localapi.SetHeaders(w.Header())
		if !s.hosts[strings.ToLower(r.Host)] {
			writeError(w, http.StatusForbidden, "unexpected Host header")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) tokenGuard(next http.HandlerFunc) http.Handler {
	return s.tokenOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		next(w, r)
	}))
}

// tokenOnly refuses a request without the launcher's token.
func (s *Server) tokenOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
			writeError(w, http.StatusUnauthorized, "missing or wrong token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleLocal gives a request to the node's local API when this process runs
// the node.
func (s *Server) handleLocal(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	api, starting := s.api, s.cancel != nil
	s.mu.Unlock()
	if api == nil {
		msg := "the node is not running; start it on the Node page"
		if starting {
			msg = "the node is starting or stopping; try again in a moment"
		} else if node.Running(s.nodeDir()) {
			msg = "the node runs from another program (imece node), whose dashboard is not here; stop it and start the node on the Node page"
		}
		writeError(w, http.StatusConflict, msg)
		return
	}
	api.ServeHTTP(w, r)
}

var staticFiles = map[string][2]string{
	"/":              {"index.html", "text/html; charset=utf-8"},
	"/app.js":        {"app.js", "text/javascript; charset=utf-8"},
	"/app.css":       {"app.css", "text/css; charset=utf-8"},
	"/base.css":      {"base.css", "text/css; charset=utf-8"},
	"/dashboard":     {"dashboard.html", "text/html; charset=utf-8"},
	"/dashboard.js":  {"dashboard.js", "text/javascript; charset=utf-8"},
	"/dashboard.css": {"dashboard.css", "text/css; charset=utf-8"},
	"/agent":         {"agent.html", "text/html; charset=utf-8"},
	"/agent.js":      {"agent.js", "text/javascript; charset=utf-8"},
	"/agent.css":     {"agent.css", "text/css; charset=utf-8"},
}

// staticHandler serves the pages. They hold no node data and check no token.
func staticHandler() http.Handler {
	sub, err := fs.Sub(assets, "assets")
	if err != nil {
		panic(err) // embedded at build time
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, ok := staticFiles[r.URL.Path]
		if !ok || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			http.NotFound(w, r)
			return
		}
		raw, err := fs.ReadFile(sub, f[0])
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", f[1])
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(raw))
	})
}

// ---------- state ----------

// State is what the page shows. It never holds the secret.
type State struct {
	Dir         string       `json:"dir"`
	Configured  bool         `json:"configured"`
	Network     string       `json:"network,omitempty"`
	Running     bool         `json:"running"`   // this launcher runs the node
	Elsewhere   bool         `json:"elsewhere"` // another process runs it (it holds the node's lock)
	Dashboard   bool         `json:"dashboard"` // /dashboard works: this launcher runs the node
	LastError   string       `json:"last_error,omitempty"`
	DefaultName string       `json:"default_name,omitempty"`
	Recent      []string     `json:"recent,omitempty"` // node folders chosen before, newest first
	Worker      *WorkerState `json:"worker,omitempty"` // the second node of this machine, if there is one
	Agent       *AgentState  `json:"agent,omitempty"`  // the agent that does the tasks; nil with no network
}

func (s *Server) state() State {
	dir := s.nodeDir()
	st := State{Dir: dir, Recent: s.recent(), DefaultName: s.opt.DefName}
	if sec, err := node.ReadSecret(dir); err == nil {
		st.Configured = true
		st.Network = sec.NetworkID()
	}
	s.mu.Lock()
	st.Running = s.cancel != nil
	st.LastError = s.lastErr
	s.mu.Unlock()
	st.Elsewhere = !st.Running && node.Running(dir)
	st.Dashboard = st.Running
	st.Worker = s.workerState()
	st.Agent = s.agentState()
	return st
}

func (s *Server) handleState(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.state())
}

// ---------- make or join a network ----------

type setupBody struct {
	Name   string `json:"name"`
	Port   int    `json:"port"`
	Secret string `json:"secret"`
}

func (b setupBody) setup() (node.Setup, error) {
	name := strings.TrimSpace(b.Name)
	if name == "" {
		return node.Setup{}, errors.New("give this node a name")
	}
	if b.Port < 0 || b.Port > 65535 {
		return node.Setup{}, errors.New("the port must be between 0 and 65535")
	}
	return node.Setup{Name: name, Port: b.Port}, nil
}

func decode(r *http.Request, v any) error {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return errors.New("malformed request")
	}
	return nil
}

// nodeDir is the node folder the page works on now.
func (s *Server) nodeDir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dir
}

// Dir is the node folder the page works on now.
func (s *Server) Dir() string { return s.nodeDir() }

func (s *Server) configured() bool {
	_, err := node.ReadSecret(s.nodeDir())
	return err == nil
}

func (s *Server) handleInit(w http.ResponseWriter, r *http.Request) {
	var b setupBody
	if err := decode(r, &b); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	setup, err := b.setup()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.configured() {
		writeError(w, http.StatusConflict, "this machine already has a node")
		return
	}
	secret, err := node.Init(s.nodeDir(), setup)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"secret": secret.String(), "network": secret.NetworkID()})
}

func (s *Server) handleJoin(w http.ResponseWriter, r *http.Request) {
	var b setupBody
	if err := decode(r, &b); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	setup, err := b.setup()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	secret, err := p2p.ParseSecret(b.Secret)
	if err != nil {
		writeError(w, http.StatusBadRequest, "that is not a network secret: "+err.Error())
		return
	}
	if s.configured() {
		writeError(w, http.StatusConflict, "this machine already has a node")
		return
	}
	if err := node.Join(s.nodeDir(), setup, secret); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"network": secret.NetworkID()})
}

// ---------- start and stop ----------

// begin starts the node in this process. On success it returns the channels
// that close when the node is ready and when it has ended; otherwise an HTTP
// status and the reason.
func (s *Server) begin() (ready, done <-chan struct{}, code int, msg string) {
	s.mu.Lock()
	dir := s.dir
	if _, err := node.ReadSecret(dir); err != nil {
		s.mu.Unlock()
		return nil, nil, http.StatusConflict, "make a network or join one first"
	}
	if s.cancel != nil {
		s.mu.Unlock()
		return nil, nil, http.StatusConflict, "the node is already running"
	}
	if node.Running(dir) {
		s.mu.Unlock()
		return nil, nil, http.StatusConflict, "another process already runs this node; stop it first"
	}
	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	readyCh := make(chan struct{})
	var once sync.Once
	s.cancel, s.done, s.lastErr = cancel, doneCh, ""
	s.mu.Unlock()

	go func() {
		err := s.opt.Run(ctx, dir, s.opt.LocalPort, func(api http.Handler) {
			s.mu.Lock()
			s.api = api
			s.mu.Unlock()
			once.Do(func() { close(readyCh) })
		})
		s.mu.Lock()
		s.cancel, s.api = nil, nil
		if err != nil && ctx.Err() == nil {
			s.lastErr = err.Error()
		}
		s.mu.Unlock()
		cancel()
		close(doneCh)
	}()
	return readyCh, doneCh, 0, ""
}

// Autostart starts the node, and its worker, when the machine has them, as a
// service does at login. It does not wait; a failure shows on the page.
// Nothing happens when there is no network yet or another process runs them.
func (s *Server) Autostart() {
	_, _, _, _ = s.begin()
	_, _, _, _ = s.beginWorker()
}

func (s *Server) handleStart(w http.ResponseWriter, _ *http.Request) {
	ready, done, code, msg := s.begin()
	if code != 0 {
		writeError(w, code, msg)
		return
	}
	s.waitStarted(w, ready, done, func() string {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.lastErr
	}, s.stopNode)
}

// stopNode ends the node this launcher runs and waits for it to finish.
func (s *Server) stopNode() bool {
	s.mu.Lock()
	cancel, done := s.cancel, s.done
	s.api = nil // no request reaches a node that is going down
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

func (s *Server) handleStop(w http.ResponseWriter, _ *http.Request) {
	if !s.stopAgentFor(s.nodeDir()) || !s.stopNode() {
		writeError(w, http.StatusGatewayTimeout, "the node is still shutting down")
		return
	}
	writeJSON(w, http.StatusOK, s.state())
}

// ---------- the secret ----------

// busy says whether the node or its worker runs, here or in another
// process: the secret cannot change under a running node.
func (s *Server) busy() bool {
	st := s.state()
	return st.Running || st.Elsewhere || (st.Worker != nil && (st.Worker.Running || st.Worker.Elsewhere))
}

// setSecret gives the node, and its worker if there is one, a new secret:
// the worker stays in the node's network.
func (s *Server) setSecret(secret p2p.Secret) error {
	if err := node.SetSecret(s.nodeDir(), secret); err != nil {
		return err
	}
	if wd := WorkerDir(s.nodeDir()); s.workerState() != nil {
		return node.SetSecret(wd, secret)
	}
	return nil
}

func (s *Server) handleSecret(w http.ResponseWriter, _ *http.Request) {
	secret, err := node.ReadSecret(s.nodeDir())
	if err != nil {
		writeError(w, http.StatusNotFound, "no network yet")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"secret": secret.String(), "network": secret.NetworkID()})
}

func (s *Server) handleSecretNew(w http.ResponseWriter, _ *http.Request) {
	if !s.configured() {
		writeError(w, http.StatusConflict, "no network yet")
		return
	}
	if s.busy() {
		writeError(w, http.StatusConflict, "stop the node and its worker before changing the secret")
		return
	}
	secret, err := p2p.NewSecret()
	if err == nil {
		err = s.setSecret(secret)
	}
	if err != nil {
		writeError(w, changeCode(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"secret": secret.String(), "network": secret.NetworkID()})
}

func (s *Server) handleSecretSet(w http.ResponseWriter, r *http.Request) {
	var b setupBody
	if err := decode(r, &b); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	secret, err := p2p.ParseSecret(b.Secret)
	if err != nil {
		writeError(w, http.StatusBadRequest, "that is not a network secret: "+err.Error())
		return
	}
	if !s.configured() {
		writeError(w, http.StatusConflict, "no network yet")
		return
	}
	if s.busy() {
		writeError(w, http.StatusConflict, "stop the node and its worker before changing the secret")
		return
	}
	if err := s.setSecret(secret); err != nil {
		writeError(w, changeCode(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"network": secret.NetworkID()})
}

// changeCode is the status for a failed change to a node's folder: 409 when
// the node started between busy() and the change, which then holds its lock.
func changeCode(err error) int {
	if errors.Is(err, node.ErrRunning) {
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

// ---------- delete the node ----------

// keepOnDelete are the files in the node directory that are not the node's:
// the launcher's address, the MCP token, which agents are set up with, and
// the settings of the app's agent.
var keepOnDelete = []string{FileName, FileName + ".tmp", MCPTokenFile, agentFile}

// handleDelete deletes the node of this machine: its key, secret, queue and
// files. The node must be stopped, and the body must name its network, so a
// stray call does nothing.
func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Network string `json:"network"`
	}
	if err := decode(r, &b); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	sec, err := node.ReadSecret(s.nodeDir())
	if err != nil {
		writeError(w, http.StatusConflict, "there is no node on this machine")
		return
	}
	if b.Network != sec.NetworkID() {
		writeError(w, http.StatusBadRequest, "the network id does not match this node's")
		return
	}
	if s.busy() {
		writeError(w, http.StatusConflict, "stop the node and its worker before deleting it")
		return
	}
	// The worker goes with the node: it holds the same network's secret.
	if s.workerState() != nil {
		if err := node.Remove(WorkerDir(s.nodeDir()), keepOnDelete...); err != nil {
			writeError(w, changeCode(err), err.Error())
			return
		}
	}
	if err := node.Remove(s.nodeDir(), keepOnDelete...); err != nil {
		writeError(w, changeCode(err), err.Error())
		return
	}
	s.mu.Lock()
	s.lastErr = ""
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, s.state())
}

// ---------- json ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
