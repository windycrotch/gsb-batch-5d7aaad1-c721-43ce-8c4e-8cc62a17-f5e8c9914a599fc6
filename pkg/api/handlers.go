package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/leandronunes07/cnpj-rfb/pkg/config"
	"github.com/leandronunes07/cnpj-rfb/pkg/database"
	"github.com/leandronunes07/cnpj-rfb/pkg/etl"
	"github.com/leandronunes07/cnpj-rfb/pkg/search"
)

var nonAlphanumericRegex = regexp.MustCompile(`[^a-zA-Z0-9]`)

type APIHandler struct {
	cfg          *config.Config
	db           database.DBDriver
	runManager   *etl.RunManager
	rateLimiter  *RateLimiter   // nil when Redis isn't configured — rate limiting is then simply skipped
	searchClient *search.Client // nil when Meilisearch isn't configured — HandleSearch then always uses SQL

	// statsMu guards statsCache/statsCachedAt and is held for the whole
	// duration of a cache-miss GetStats() call (not just the map access) —
	// see cachedStats for why that matters.
	statsMu       sync.Mutex
	statsCache    map[string]interface{}
	statsCachedAt time.Time
}

func NewAPIHandler(cfg *config.Config, db database.DBDriver, runManager *etl.RunManager, rateLimiter *RateLimiter, searchClient *search.Client) *APIHandler {
	return &APIHandler{
		cfg:          cfg,
		db:           db,
		runManager:   runManager,
		rateLimiter:  rateLimiter,
		searchClient: searchClient,
	}
}

// statsCacheTTL bounds how often GET /api/v1/status actually hits the
// database. GetStats runs a handful of COUNT(*) queries that are full table
// scans on the driver's biggest tables — verified live against MySQL 8.4
// with 70M+ rows: 30-60s+ each. The dashboard polls this endpoint every 15s
// on its own; without a cache, overlapping polls (multiple tabs, or a slow
// query outliving the next poll) stack up concurrent COUNT(*) queries faster
// than any of them finish, and the endpoint effectively never responds
// (reproduced live: 7 queries piled up, none returning). cachedStats holds
// statsMu for the entire cache-miss fetch, not just the map read/write, so
// concurrent callers during a refresh queue up behind the one real query
// instead of each starting their own.
const statsCacheTTL = 30 * time.Second

func (h *APIHandler) cachedStats() (map[string]interface{}, error) {
	h.statsMu.Lock()
	defer h.statsMu.Unlock()

	if h.statsCache != nil && time.Since(h.statsCachedAt) < statsCacheTTL {
		return h.statsCache, nil
	}

	stats, err := h.db.GetStats()
	if err != nil {
		return nil, err
	}

	h.statsCache = stats
	h.statsCachedAt = time.Now()
	return h.statsCache, nil
}

func (h *APIHandler) AuthMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-API-Token")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")

		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}

		token := r.Header.Get("X-API-Token")
		if token == "" {
			authHeader := r.Header.Get("Authorization")
			if strings.HasPrefix(authHeader, "Bearer ") {
				token = strings.TrimPrefix(authHeader, "Bearer ")
			}
		}
		if token == "" {
			token = r.URL.Query().Get("token")
		}

		if subtle.ConstantTimeCompare([]byte(token), []byte(h.cfg.APIToken)) != 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]string{
				"error": "Não autorizado. Token de API inválido ou ausente.",
			})
			return
		}

		// Rate limiting is keyed by client, not by token: every caller
		// shares the single API_TOKEN, so limiting by token would just be
		// a global limit for the whole API rather than a per-client one.
		// Checked only after auth succeeds, so failed-auth attempts don't
		// burn through a legitimate client's budget.
		if h.rateLimiter != nil {
			allowed, retryAfter, err := h.rateLimiter.Allow(r.Context(), clientIP(r))
			if err != nil {
				log.Printf("[RateLimiter] Warning: %v — permitindo a requisição (fail-open).", err)
			} else if !allowed {
				w.Header().Set("Retry-After", fmt.Sprintf("%.0f", retryAfter.Seconds()))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				json.NewEncoder(w).Encode(map[string]string{
					"error": "Limite de requisições excedido. Tente novamente em instantes.",
				})
				return
			}
		}

		next(w, r)
	}
}

func (h *APIHandler) HandleGetCNPJ(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	path := r.URL.Path
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 4 {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "CNPJ não informado na URL"})
		return
	}

	rawCNPJ := parts[3]
	cleanCNPJ := nonAlphanumericRegex.ReplaceAllString(rawCNPJ, "")

	if len(cleanCNPJ) != 14 {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "CNPJ inválido. Deve conter exatamente 14 caracteres alfanuméricos."})
		return
	}

	if len(parts) >= 5 && parts[4] == "historico" {
		h.handleCNPJHistory(w, cleanCNPJ)
		return
	}

	cnpjData, err := h.db.GetCNPJ(cleanCNPJ)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(cnpjData)
}

// handleCNPJHistory backs GET /api/v1/cnpj/{cnpj}/historico. Changes are
// recorded per cnpj_basico (the first 8 digits — the company itself,
// shared by every one of its establishments/filiais), not per full 14-digit
// CNPJ, so this looks up by that prefix. Only populated for drivers that
// implement real change tracking (MySQL today, see pkg/database) — others
// return an empty list, not an error.
func (h *APIHandler) handleCNPJHistory(w http.ResponseWriter, cleanCNPJ string) {
	cnpjBasico := cleanCNPJ[:8]

	history, err := h.db.GetChangeHistory(cnpjBasico)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"cnpj_basico": cnpjBasico,
		"total_count": len(history),
		"mudancas":    history,
	})
}

func (h *APIHandler) HandleSearch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	query := r.URL.Query().Get("q")
	if query == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "Parâmetro 'q' (busca) é obrigatório."})
		return
	}

	uf := r.URL.Query().Get("uf")
	limitStr := r.URL.Query().Get("limit")
	limit := 20
	if limitStr != "" {
		if l, err := strconv.Atoi(limitStr); err == nil && l > 0 && l <= 100 {
			limit = l
		}
	}

	results, source, err := h.search(query, uf, limit)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"query":       query,
		"uf":          uf,
		"total_count": len(results),
		"results":     results,
		"source":      source, // "meilisearch" or "sql" — which engine actually served this request
	})
}

// search tries Meilisearch first when configured, falling back to the
// SQL-based search (pkg/database — LIKE, or the driver's own acceleration,
// see docs/API.md) whenever Meilisearch isn't configured or the query
// against it fails. Response shape is identical either way, so API
// consumers don't need to care which one answered.
func (h *APIHandler) search(query, uf string, limit int) ([]map[string]interface{}, string, error) {
	if h.searchClient != nil {
		docs, err := h.searchClient.Search(query, uf, limit)
		if err == nil {
			results := make([]map[string]interface{}, len(docs))
			for i, d := range docs {
				results[i] = map[string]interface{}{
					"cnpj":          d.CNPJ,
					"razao_social":  d.RazaoSocial,
					"nome_fantasia": d.NomeFantasia,
					"uf":            d.UF,
					"cnae":          d.CNAE,
				}
			}
			return results, "meilisearch", nil
		}
		log.Printf("[Search] Warning: consulta ao Meilisearch falhou (%v), usando busca SQL como fallback.", err)
	}

	results, err := h.db.SearchCNPJ(query, uf, limit)
	if err != nil {
		return nil, "", err
	}
	return results, "sql", nil
}

func (h *APIHandler) HandleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	stats, err := h.cachedStats()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "online",
		"engine": "Go ETL Engine v2.0",
		"stats":  stats,
	})
}

// HandleTriggerETL answers a manual trigger with a distinguishable
// acceptance result instead of an opaque "started in background":
//
//   - 202 Accepted + the run object — a new run was accepted (queued).
//   - 409 Conflict + the currently active run — a run is already in
//     progress; no second download/import is spawned.
//   - 503 Service Unavailable — the service is shutting down and no longer
//     accepts new runs.
func (h *APIHandler) HandleTriggerETL(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	run, err := h.runManager.Trigger(etl.TriggerManual)
	switch {
	case errors.Is(err, etl.ErrShuttingDown):
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
	case errors.Is(err, etl.ErrRunInProgress):
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error":       err.Error(),
			"current_run": h.runManager.Current(),
		})
	case err != nil:
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
	default:
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"message": "Execução do ETL aceita e enfileirada. Acompanhe pelo id da execução.",
			"run":     run,
		})
	}
}

// HandleListRuns backs GET /api/v1/etl/runs — every run this process knows
// about, newest first, each with its current phase and (when finished) end
// time and error.
func (h *APIHandler) HandleListRuns(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"runs": h.runManager.List(),
	})
}

// HandleGetRun backs GET /api/v1/etl/runs/{id}. The special id "current"
// returns the active run (or {"run": null} when idle), which is what the
// dashboard polls while a run is in flight.
func (h *APIHandler) HandleGetRun(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	id := strings.TrimPrefix(r.URL.Path, "/api/v1/etl/runs/")
	if id == "" || id == "current" {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"run": h.runManager.Current(),
		})
		return
	}

	run := h.runManager.Get(id)
	if run == nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "Execução não encontrada."})
		return
	}
	json.NewEncoder(w).Encode(run)
}
