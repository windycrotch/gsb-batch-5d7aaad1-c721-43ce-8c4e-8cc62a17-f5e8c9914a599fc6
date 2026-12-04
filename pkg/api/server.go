package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"

	"github.com/redis/go-redis/v9"

	"github.com/leandronunes07/cnpj-rfb/pkg/config"
	"github.com/leandronunes07/cnpj-rfb/pkg/database"
	"github.com/leandronunes07/cnpj-rfb/pkg/etl"
	"github.com/leandronunes07/cnpj-rfb/pkg/search"
	"github.com/leandronunes07/cnpj-rfb/pkg/web"
)

type Server struct {
	cfg          *config.Config
	db           database.DBDriver
	runManager   *etl.RunManager
	redisClient  *redis.Client  // nil when REDIS_ADDR isn't configured/reachable
	searchClient *search.Client // nil when MEILISEARCH_HOST isn't configured/reachable

	mu         sync.Mutex
	httpServer *http.Server
}

func NewServer(cfg *config.Config, db database.DBDriver, runManager *etl.RunManager, redisClient *redis.Client, searchClient *search.Client) *Server {
	return &Server{
		cfg:          cfg,
		db:           db,
		runManager:   runManager,
		redisClient:  redisClient,
		searchClient: searchClient,
	}
}

func (s *Server) Start() error {
	var rateLimiter *RateLimiter
	if s.redisClient != nil {
		rateLimiter = NewRateLimiter(s.redisClient, s.cfg.RateLimitPerMinute)
		log.Printf("[API Server] Rate limiting ativo: %d requisições/minuto por cliente.", s.cfg.RateLimitPerMinute)
	}

	handler := NewAPIHandler(s.cfg, s.db, s.runManager, rateLimiter, s.searchClient)
	mux := http.NewServeMux()

	// API REST Endpoints (Autenticados por API_TOKEN)
	mux.HandleFunc("/api/v1/cnpj/", handler.AuthMiddleware(handler.HandleGetCNPJ))
	mux.HandleFunc("/api/v1/busca", handler.AuthMiddleware(handler.HandleSearch))
	mux.HandleFunc("/api/v1/status", handler.AuthMiddleware(handler.HandleStatus))
	mux.HandleFunc("/api/v1/trigger-etl", handler.AuthMiddleware(handler.HandleTriggerETL))
	mux.HandleFunc("/api/v1/etl/runs", handler.AuthMiddleware(handler.HandleListRuns))
	mux.HandleFunc("/api/v1/etl/runs/", handler.AuthMiddleware(handler.HandleGetRun))
	mux.HandleFunc("/api/v1/events", handler.AuthMiddleware(GlobalBroadcaster.ServeHTTP))

	// Web Dashboard Static UI (Embedded HTML/CSS/JS)
	mux.Handle("/", web.StaticHandler())

	addr := fmt.Sprintf(":%d", s.cfg.APIPort)
	log.Printf("[API Server] Servidor HTTP Microservice + Dashboard Web iniciado na porta %s", addr)
	log.Printf("[API Server] Dashboard Web acessível em: http://localhost:%d", s.cfg.APIPort)

	srv := &http.Server{Addr: addr, Handler: mux}
	s.mu.Lock()
	s.httpServer = srv
	s.mu.Unlock()

	err := srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		// Shutdown() was called as part of the graceful-stop sequence —
		// that's the normal way the server ends, not a failure.
		return nil
	}
	return err
}

// Shutdown gracefully stops the HTTP layer: it first closes the live SSE
// log streams (so dashboard connections end instead of hanging until their
// own keepalive dies), then shuts the HTTP server down, waiting for
// in-flight requests up to the context's deadline.
func (s *Server) Shutdown(ctx context.Context) error {
	GlobalBroadcaster.Close()

	s.mu.Lock()
	srv := s.httpServer
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Shutdown(ctx)
}
