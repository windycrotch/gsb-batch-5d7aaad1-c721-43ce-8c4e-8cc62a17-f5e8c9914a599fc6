// Package server exposes magellan's shared BMC service core (pkg/service) over a
// REST API, so other OpenCHAMI tools can delegate discovery, inventory, and
// power operations to a long-lived magellan daemon instead of each talking to
// BMCs directly (RFD #133). The CLI and this daemon drive the same in-process
// service.Service, so behavior stays identical across front-ends.
package server

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/openchami/magellan/internal/idempotency"
	"github.com/openchami/magellan/pkg/service"
	"github.com/rs/zerolog/log"
)

// DefaultRequestTimeout bounds how long a single API request may run before the
// server cancels its context. BMC operations can be slow, so it is generous.
const DefaultRequestTimeout = 120 * time.Second

// shutdownGrace bounds the overall graceful shutdown.
const shutdownGrace = 20 * time.Second

// drainObserveWindow is how long phase 1 waits with the listener still open
// after the write gate flips, so callers can observe the draining state (503
// on new writes, 200 on health and reads) before the listener closes.
const drainObserveWindow = 3 * time.Second

// Config configures the daemon HTTP server.
type Config struct {
	// Addr is the listen address, e.g. ":8500".
	Addr string
	// TLSCert and TLSKey, when both set, enable HTTPS.
	TLSCert string
	TLSKey  string
	// AuthToken, when non-empty, requires a matching `Authorization: Bearer`
	// token on all /v1 routes. Empty disables auth (suitable behind a gateway).
	AuthToken string
	// RequestTimeout overrides DefaultRequestTimeout when > 0.
	RequestTimeout time.Duration
	// IdempotencyStorePath is the SQLite file backing power-write idempotency
	// records. Empty keeps records in memory only (they do not survive restart).
	IdempotencyStorePath string
	// IdempotencyTTL overrides idempotency.DefaultTTL when > 0.
	IdempotencyTTL time.Duration
	// ShutdownGrace overrides the shutdownGrace constant when > 0. It exists
	// primarily so tests can stretch the drain window beyond their probe
	// latency; production callers leave it zero to use the default.
	ShutdownGrace time.Duration
}

// Server is the magellan REST daemon. It is a thin HTTP front-end over a
// service.Service; it holds no BMC logic of its own.
type Server struct {
	svc     *service.Service
	cfg     Config
	handler http.Handler
	idem    *idempotency.Store
	// inFlight tracks every request currently being handled so graceful
	// shutdown can wait for them to reach a terminal state.
	inFlight sync.WaitGroup
}

// New builds a Server over the given service core.
func New(svc *service.Service, cfg Config) *Server {
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = DefaultRequestTimeout
	}
	idem, err := idempotency.Open(idempotency.Config{
		Path: cfg.IdempotencyStorePath,
		TTL:  cfg.IdempotencyTTL,
	})
	if err != nil {
		// The daemon cannot honor its idempotency guarantees without the store;
		// fail loudly rather than silently issuing duplicate power actions.
		log.Fatal().Err(err).Msg("could not open idempotency store")
	}
	s := &Server{svc: svc, cfg: cfg, idem: idem}
	s.handler = s.routes()
	return s
}

// Handler returns the server's HTTP handler, primarily for testing.
func (s *Server) Handler() http.Handler { return s.handler }

func (s *Server) routes() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(s.requestLogger)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Timeout(s.cfg.RequestTimeout))
	// Track in-flight requests so graceful shutdown can converge on them.
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.inFlight.Add(1)
			defer s.inFlight.Done()
			next.ServeHTTP(w, r)
		})
	})

	// Liveness/readiness are unauthenticated so orchestrators can probe them.
	r.Get("/healthz", s.handleHealthz)
	r.Get("/readyz", s.handleReadyz)

	r.Route("/v1", func(r chi.Router) {
		if s.cfg.AuthToken != "" {
			r.Use(s.requireBearer)
		}
		r.Post("/inventory", s.handleInventory)
		r.Get("/power", s.handlePowerState)
		r.Get("/power/reset-types", s.handleResetTypes)
		// Drain handling lives in the handler: during shutdown only brand-new
		// keys are refused, while replays and in-flight merges of known keys
		// converge. Reads and health probes never touch the gate at all.
		r.Post("/power", s.handlePowerAction)
	})

	return r
}

// IdempotencyStore exposes the backing store, primarily for tests that need to
// close it or inspect its state.
func (s *Server) IdempotencyStore() *idempotency.Store { return s.idem }

// Close releases the idempotency store.
func (s *Server) Close() error {
	if s.idem == nil {
		return nil
	}
	return s.idem.Close()
}

// ListenAndServe runs the server until ctx is cancelled, then drains in-flight
// requests within shutdownGrace. It serves HTTPS when TLS cert/key are set.
//
// Shutdown is deliberately two-phased. First the idempotency drain gate flips
// while the listener stays open: brand-new power writes get 503, replays and
// in-flight merges of known keys converge, and health/read endpoints keep
// answering. Only after in-flight requests settle (or the grace period ends)
// is the listener closed, so an orchestrator probing /healthz during the drain
// never sees a connection refusal.
func (s *Server) ListenAndServe(ctx context.Context) error {
	defer func() { _ = s.Close() }()
	httpSrv := &http.Server{Addr: s.cfg.Addr, Handler: s.handler}

	errCh := make(chan error, 1)
	go func() {
		tls := s.cfg.TLSCert != "" && s.cfg.TLSKey != ""
		log.Info().Str("addr", s.cfg.Addr).Bool("tls", tls).Bool("auth", s.cfg.AuthToken != "").Msg("magellan daemon listening")
		var err error
		if tls {
			err = httpSrv.ListenAndServeTLS(s.cfg.TLSCert, s.cfg.TLSKey)
		} else {
			err = httpSrv.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		log.Info().Msg("shutting down magellan daemon: rejecting new power requests and draining in-flight work")
		// Phase 1: refuse new power writes while the listener remains open.
		s.idem.BeginDrain()

		gracePeriod := shutdownGrace
		if s.cfg.ShutdownGrace > 0 {
			gracePeriod = s.cfg.ShutdownGrace
		}
		drained := make(chan struct{})
		go func() {
			s.inFlight.Wait()
			close(drained)
		}()
		grace := time.NewTimer(gracePeriod)
		defer grace.Stop()
		observe := time.NewTimer(drainObserveWindow)
		defer observe.Stop()
		select {
		case <-drained:
			log.Info().Msg("all in-flight requests reached a terminal state")
		case <-observe.C:
			// Keep draining until the overall grace period expires; this window
			// only guarantees the drain state is observable over the still-open
			// listener.
			select {
			case <-drained:
				log.Info().Msg("all in-flight requests reached a terminal state")
			case <-grace.C:
				log.Warn().Dur("grace", gracePeriod).Msg("grace period elapsed with requests still in flight; closing listener")
			}
		case <-grace.C:
			log.Warn().Dur("grace", gracePeriod).Msg("grace period elapsed with requests still in flight; closing listener")
		}

		// Phase 2: stop accepting new connections and return. Requests still
		// running when the grace period expired are abandoned by the HTTP
		// layer; their idempotency records remain on disk and are recovered on
		// the next start as issued-but-unconfirmed rather than retried.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			log.Error().Err(err).Msg("listener shutdown returned an error")
			return err
		}
		return nil
	}
}
