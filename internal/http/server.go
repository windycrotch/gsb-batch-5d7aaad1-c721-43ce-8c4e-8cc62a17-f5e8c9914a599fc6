package http

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/reugn/auth-server/internal/auth"
	"github.com/reugn/auth-server/internal/config"
	"github.com/reugn/auth-server/internal/proxy"
	"github.com/reugn/auth-server/internal/repository"
	"github.com/reugn/auth-server/internal/util/httputil"
	"golang.org/x/time/rate"
)

// defaultDrainTimeout is used when no shutdown drain timeout is configured.
const defaultDrainTimeout = 15 * time.Second

// Option configures a Server at construction time.
type Option func(*Server)

// WithConfigPath sets the configuration file path that is polled for
// white-list hot reloads. It normally receives the --config flag value.
func WithConfigPath(path string) Option {
	return func(ws *Server) {
		ws.configPath = path
	}
}

// WithDrainTimeout overrides the finite window granted to in-flight requests
// during graceful shutdown.
func WithDrainTimeout(timeout time.Duration) Option {
	return func(ws *Server) {
		if timeout > 0 {
			ws.drainTimeout = timeout
		}
	}
}

// WithRateLimiterOptions passes options to the per-IP rate limiter.
func WithRateLimiterOptions(opts ...RateLimiterOption) Option {
	return func(ws *Server) {
		ws.limiterOptions = append(ws.limiterOptions, opts...)
	}
}

// Server represents the entry point to interact with the service via HTTP requests.
type Server struct {
	address      string
	version      string
	parser       proxy.RequestParser
	repository   repository.Repository
	rateLimiter  *IPRateLimiter
	whiteList    *WhiteListManager
	jwtGenerator *auth.JWTGenerator
	jwtValidator *auth.JWTValidator

	// lifecycle tuning
	configPath     string
	idleTTL        time.Duration
	sweepInterval  time.Duration
	reloadInterval time.Duration
	drainTimeout   time.Duration
	limiterOptions []RateLimiterOption

	// lifecycle state; guarded by lifecycleMu where noted.
	lifecycleMu  sync.Mutex
	httpServer   *http.Server
	listener     net.Listener
	bgCtx        context.Context
	bgCancel     context.CancelFunc
	bgWG         sync.WaitGroup
	readyCh      chan struct{}
	shutdownOnce sync.Once
	shutdownErr  error
	shutdownCh   chan struct{}

	// testHandler, when non-nil, replaces the routed mux as the terminal
	// handler. The rate-limit/white-list middleware is still applied.
	testHandler http.Handler
}

// runtimeTuning holds the resolved background-loop and shutdown timings.
type runtimeTuning struct {
	configPath     string
	idleTTL        time.Duration
	sweepInterval  time.Duration
	reloadInterval time.Duration
	drainTimeout   time.Duration
}

// loadRuntimeTuning resolves the runtime section of the configuration,
// falling back to built-in defaults for missing or non-positive values.
func loadRuntimeTuning(cfg *config.Service) runtimeTuning {
	tuning := runtimeTuning{
		idleTTL:        DefaultIdleTTL,
		sweepInterval:  DefaultSweepInterval,
		reloadInterval: DefaultWhitelistReloadInterval,
		drainTimeout:   defaultDrainTimeout,
	}
	if cfg.Runtime == nil {
		return tuning
	}
	tuning.configPath = cfg.Runtime.ConfigPath
	if d := cfg.Runtime.RateBucketIdleTTL.Std(); d > 0 {
		tuning.idleTTL = d
	}
	if d := cfg.Runtime.RateBucketSweepInterval.Std(); d > 0 {
		tuning.sweepInterval = d
	}
	if d := cfg.Runtime.WhitelistReloadInterval.Std(); d > 0 {
		tuning.reloadInterval = d
	}
	if d := cfg.Runtime.ShutdownDrainTimeout.Std(); d > 0 {
		tuning.drainTimeout = d
	}
	return tuning
}

// newConfiguredRateLimiter builds the per-IP limiter from the rate config and
// the resolved idle TTL. Extra options (e.g. a test clock) are applied last.
func newConfiguredRateLimiter(cfg *config.Service, idleTTL time.Duration,
	extra ...RateLimiterOption) *IPRateLimiter {
	options := make([]RateLimiterOption, 0, len(extra)+1)
	options = append(options, WithIdleTTL(idleTTL))
	options = append(options, extra...)
	return NewIPRateLimiter(rate.Limit(cfg.HTTP.Rate.Tps), cfg.HTTP.Rate.Size, options...)
}

// NewServer returns a new instance of Server.
// It initializes the server with the given version, keys, and configuration.
func NewServer(version string, keys *auth.Keys, cfg *config.Service, opts ...Option) (*Server, error) {
	address := fmt.Sprintf("%s:%d", cfg.HTTP.Host, cfg.HTTP.Port)
	repo, err := cfg.Repository()
	if err != nil {
		return nil, err
	}

	// get the signing method
	signingMethod, err := cfg.SigningMethodRSA()
	if err != nil {
		return nil, err
	}

	// get the initial IP white list
	ipWhiteList, err := NewIPWhiteList(cfg.HTTP.Rate.WhiteList)
	if err != nil {
		return nil, err
	}

	tuning := loadRuntimeTuning(cfg)
	ws := &Server{
		address:        address,
		version:        version,
		parser:         cfg.RequestParser(),
		repository:     repo,
		whiteList:      NewWhiteListManager(ipWhiteList),
		jwtGenerator:   auth.NewJWTGenerator(keys, signingMethod),
		jwtValidator:   auth.NewJWTValidator(keys, repo),
		configPath:     tuning.configPath,
		idleTTL:        tuning.idleTTL,
		sweepInterval:  tuning.sweepInterval,
		reloadInterval: tuning.reloadInterval,
		drainTimeout:   tuning.drainTimeout,
		readyCh:        make(chan struct{}),
		shutdownCh:     make(chan struct{}),
	}

	// Apply caller options (e.g. test clocks or shortened drain windows).
	for _, opt := range opts {
		opt(ws)
	}
	ws.rateLimiter = newConfiguredRateLimiter(cfg, ws.idleTTL, ws.limiterOptions...)

	return ws, nil
}

// rateLimiterMiddleware enforces the per-IP token bucket unless the source
// IP is covered by the currently active white list.
func (ws *Server) rateLimiterMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// get the IP from the remote address
		ip, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError),
				http.StatusInternalServerError)
			return
		}

		// Load the current white-list snapshot once per request. A reload
		// swapping the atomic pointer mid-request cannot change the decision
		// already made here, so in-flight requests are unaffected.
		if ws.whiteList.Allowed(ip) {
			next.ServeHTTP(w, r)
			return
		}

		// Acquire a lease for the IP bucket. The lease pins the bucket
		// against idle reclamation for the whole duration of the request.
		lease := ws.rateLimiter.Acquire(ip)
		defer lease.Release()

		if !lease.Allow() {
			http.Error(w, http.StatusText(http.StatusTooManyRequests),
				http.StatusTooManyRequests)
			return
		}

		// serve the request
		next.ServeHTTP(w, r)
	})
}

// handler builds the HTTP handler chain: the routed mux (or a test handler)
// wrapped by the rate-limit/white-list middleware.
func (ws *Server) handler() http.Handler {
	var next http.Handler
	if ws.testHandler != nil {
		next = ws.testHandler
	} else {
		mux := http.NewServeMux()

		// root route
		mux.HandleFunc("/", rootActionHandler)

		// health route
		mux.HandleFunc("/health", healthActionHandler)

		// readiness route
		mux.HandleFunc("/ready", readyActionHandler)

		// version route
		mux.HandleFunc("/version", ws.versionActionHandler)

		// token issuing route, requires basic authentication
		mux.HandleFunc("/token", ws.tokenActionHandler)

		// authorization route, requires a JSON Web Token
		mux.HandleFunc("/auth", ws.authActionHandler)
		// prefix match for Envoy ext_authz (handles /auth/health, /auth/ready, etc.)
		mux.HandleFunc("/auth/", ws.authActionHandler)

		next = mux
	}

	return ws.rateLimiterMiddleware(next)
}

// Start initiates the HTTP server and blocks until an interrupt or
// termination signal is received. It then stops background maintenance
// tasks and performs a graceful shutdown with the configured drain window.
func (ws *Server) Start() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	slog.Info("Starting HTTP service",
		"address", ws.address,
		"idleTTL", ws.idleTTL,
		"sweepInterval", ws.sweepInterval,
		"reloadInterval", ws.reloadInterval,
		"drainTimeout", ws.drainTimeout,
		"configPath", ws.configPath)

	if err := ws.Run(ctx); err != nil {
		return err
	}
	slog.Info("HTTP service stopped gracefully")
	return nil
}

// Run listens on the configured address and serves until ctx is canceled or
// the HTTP server fails. Cancellation triggers a graceful shutdown using the
// configured drain timeout.
func (ws *Server) Run(ctx context.Context) error {
	listener, err := net.Listen("tcp", ws.address)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", ws.address, err)
	}
	return ws.ServeListener(ctx, listener)
}

// ServeListener serves HTTP requests on the provided listener. It starts the
// background janitor and white-list reloader and blocks until ctx is canceled
// (triggering graceful shutdown) or Serve returns an error.
func (ws *Server) ServeListener(ctx context.Context, listener net.Listener) error {
	ws.lifecycleMu.Lock()
	ws.listener = listener
	ws.httpServer = &http.Server{
		Handler:           ws.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	ws.bgCtx, ws.bgCancel = context.WithCancel(context.Background())
	bgCtx := ws.bgCtx
	readyCh := ws.readyCh
	ws.lifecycleMu.Unlock()

	// Background maintenance workers. They are always stopped and joined
	// before the request drain begins in Shutdown.
	ws.bgWG.Add(1)
	go func() {
		defer ws.bgWG.Done()
		ws.rateLimiter.RunJanitor(bgCtx, ws.sweepInterval)
	}()

	if ws.reloadInterval > 0 && ws.configPath != "" {
		ws.bgWG.Add(1)
		go func() {
			defer ws.bgWG.Done()
			ws.whiteList.RunReloader(bgCtx, ws.configPath, ws.reloadInterval)
		}()
	}

	serveErr := make(chan error, 1)
	go func() {
		err := ws.httpServer.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()

	// The listener is accepting and the http.Server is published.
	close(readyCh)

	select {
	case <-ctx.Done():
		drainCtx, cancel := context.WithTimeout(context.Background(), ws.drainTimeout)
		defer cancel()
		if err := ws.Shutdown(drainCtx); err != nil {
			slog.Warn("Graceful shutdown drain window expired before all requests completed",
				"error", err)
		}
		return nil
	case err := <-serveErr:
		// Serve exited on its own (e.g. listener failure). Stop maintenance
		// workers so no background action outlives the server.
		ws.stopBackground()
		return err
	}
}

// AwaitReady blocks until the server has been started with ServeListener.
// It is primarily intended for tests.
func (ws *Server) AwaitReady(ctx context.Context) error {
	ws.lifecycleMu.Lock()
	ready := ws.readyCh
	ws.lifecycleMu.Unlock()
	if ready == nil {
		return errors.New("server has not been started")
	}
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Addr returns the address of the active listener, or nil before start.
func (ws *Server) Addr() net.Addr {
	ws.lifecycleMu.Lock()
	defer ws.lifecycleMu.Unlock()
	if ws.listener == nil {
		return nil
	}
	return ws.listener.Addr()
}

// ReloadWhiteList triggers an immediate white-list reload from the
// configured configuration file. It is used by the SIGHUP handler and can
// be invoked by operators or tests. A failed reload keeps the old list.
func (ws *Server) ReloadWhiteList() error {
	if ws.configPath == "" {
		return errors.New("no configuration path is configured for white-list reload")
	}
	if _, err := ws.whiteList.ReloadFromFile(ws.configPath); err != nil {
		slog.Error("White-list reload failed; keeping the previous white list",
			"path", ws.configPath, "error", err)
		return err
	}
	return nil
}

// Shutdown stops background maintenance actions first and then gracefully
// shuts down the HTTP server: it closes listeners (stopping new connections)
// and waits for in-flight requests up to ctx. If the deadline expires before
// all requests finish, the remaining connections are force-closed.
//
// Shutdown is safe to call concurrently and multiple times; the first call
// drives the shutdown and subsequent calls wait for and return its result.
func (ws *Server) Shutdown(ctx context.Context) error {
	ws.shutdownOnce.Do(func() {
		// Step 1: cancel and join the background workers. This guarantees
		// that no white-list reload or bucket sweep runs during the drain
		// window, and that an iteration already in progress finishes.
		ws.stopBackground()

		// Step 2: stop accepting new connections and drain in-flight requests.
		shutdownErr := ws.httpServer.Shutdown(ctx)
		if shutdownErr != nil {
			// The drain window expired (or ctx was canceled). Close any
			// connections still being handled so the process can exit.
			slog.Warn("Drain window expired; force-closing remaining connections",
				"error", shutdownErr)
			if closeErr := ws.httpServer.Close(); closeErr != nil &&
				!errors.Is(closeErr, http.ErrServerClosed) {
				slog.Error("Failed to close HTTP server", "error", closeErr)
			}
		}
		ws.shutdownErr = shutdownErr
		close(ws.shutdownCh)
	})

	<-ws.shutdownCh
	return ws.shutdownErr
}

// stopBackground cancels the background context and waits for all maintenance
// goroutines to exit. It is idempotent.
func (ws *Server) stopBackground() {
	ws.lifecycleMu.Lock()
	cancel := ws.bgCancel
	ws.lifecycleMu.Unlock()
	if cancel != nil {
		cancel()
	}
	ws.bgWG.Wait()
}

func rootActionHandler(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "")
}

func healthActionHandler(w http.ResponseWriter, _ *http.Request) {
	fmt.Fprintf(w, "Ok")
}

func readyActionHandler(w http.ResponseWriter, _ *http.Request) {
	fmt.Fprintf(w, "Ok")
}

func (ws *Server) versionActionHandler(w http.ResponseWriter, _ *http.Request) {
	fmt.Fprint(w, ws.version)
}

func (ws *Server) tokenActionHandler(w http.ResponseWriter, r *http.Request) {
	slog.Debug("Token generation request")
	// get the basic authentication credentials
	user, pass, ok := r.BasicAuth()
	if !ok {
		slog.Info("Failed to get basic authentication credentials", httputil.LogAttrs(r)...)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// authenticate the user
	userDetails := ws.repository.AuthenticateBasic(user, pass)
	if userDetails == nil {
		slog.Info("Failed to authenticate user", httputil.LogAttrs(r,
			slog.String("username", user))...)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	slog.Debug("User authenticated", httputil.LogAttrs(r,
		slog.String("username", user), slog.String("role", string(userDetails.UserRole)))...)

	// generate the access token
	accessToken, err := ws.jwtGenerator.Generate(userDetails.UserName, userDetails.UserRole)
	if err != nil {
		slog.Error("Failed to generate access token", httputil.LogAttrs(r,
			slog.String("username", user), slog.Any("error", err))...)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	// marshal the access token
	marshalled, err := accessToken.Marshal()
	if err != nil {
		slog.Error("Failed to marshal access token", httputil.LogAttrs(r,
			slog.String("username", user), slog.Any("error", err))...)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	// write the access token to the response
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, marshalled)
}

func (ws *Server) authActionHandler(w http.ResponseWriter, r *http.Request) {
	slog.Debug("Token authorization request")
	requestDetails := ws.parser.ParseRequestDetails(r)
	authToken := ws.parser.ParseAuthorizationToken(r)

	// authorize the request using the JWT validator and write the response
	if !ws.jwtValidator.Authorize(authToken, requestDetails) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	// success response
	w.WriteHeader(http.StatusOK)
}
