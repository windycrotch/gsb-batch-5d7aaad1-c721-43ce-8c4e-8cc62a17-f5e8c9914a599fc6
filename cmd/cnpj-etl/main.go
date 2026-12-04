package main

import (
	"context"
	"flag"
	"log"
	"os"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/leandronunes07/cnpj-rfb/pkg/api"
	"github.com/leandronunes07/cnpj-rfb/pkg/config"
	"github.com/leandronunes07/cnpj-rfb/pkg/database"
	"github.com/leandronunes07/cnpj-rfb/pkg/etl"
	"github.com/leandronunes07/cnpj-rfb/pkg/scheduler"
	"github.com/leandronunes07/cnpj-rfb/pkg/search"
)

// connectRedis returns nil (not an error) when Redis isn't configured or
// isn't reachable — Redis is an optional accelerator here (distributed
// pipeline lock, API rate limiting), never a hard requirement, so a bad
// connection degrades the app back to single-instance/no-rate-limit
// behavior instead of refusing to start.
func connectRedis(cfg *config.Config) *redis.Client {
	if cfg.RedisAddr == "" {
		return nil
	}

	client := redis.NewClient(&redis.Options{
		Addr:     cfg.RedisAddr,
		Password: cfg.RedisPassword,
		DB:       cfg.RedisDB,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := client.Ping(ctx).Err(); err != nil {
		log.Printf("[Redis] AVISO: não foi possível conectar em %s (%v). Seguindo sem Redis: lock de execução volta a ser local (não coordena múltiplas instâncias) e rate limiting da API fica desativado.", cfg.RedisAddr, err)
		_ = client.Close()
		return nil
	}

	log.Printf("[Redis] Conectado com sucesso em %s.", cfg.RedisAddr)
	return client
}

// connectSearch returns nil when Meilisearch isn't configured or isn't
// reachable — same reasoning as connectRedis: it's an accelerator for
// GET /api/v1/busca, never a hard requirement. The SQL-based search in
// pkg/database keeps working either way.
func connectSearch(cfg *config.Config) *search.Client {
	if cfg.MeiliHost == "" {
		return nil
	}

	client := search.New(cfg.MeiliHost, cfg.MeiliAPIKey, cfg.MeiliIndex)
	if !client.Healthy() {
		log.Printf("[Search] AVISO: não foi possível conectar no Meilisearch em %s. Seguindo sem ele: busca por nome continua funcionando via SQL, sem a aceleração/ranking do Meilisearch.", cfg.MeiliHost)
		return nil
	}

	log.Printf("[Search] Conectado ao Meilisearch em %s (índice %q).", cfg.MeiliHost, cfg.MeiliIndex)
	return client
}

func main() {
	log.SetOutput(api.NewLogBroadcasterWriter())

	onceFlag := flag.Bool("once", false, "Executa o pipeline uma única vez e encerra, sem iniciar o servidor daemon.")
	flag.Parse()

	log.Println("==================================================================")
	log.Println("  Agência Taruga - www.agenciataruga.com")
	log.Println("  CNPJ Receita Federal ETL Engine & Microservice API em Go")
	log.Println("==================================================================")

	cfg, err := config.LoadConfig()
	if err != nil {
		log.Fatalf("[FATAL] Erro ao carregar configurações: %v", err)
	}

	if *onceFlag {
		cfg.RunOnce = true
	}

	// Initialize database driver
	dbDriver, err := database.NewDBDriver(cfg)
	if err != nil {
		log.Fatalf("[FATAL] Erro ao instanciar driver de banco: %v", err)
	}

	if err := dbDriver.Connect(); err != nil {
		log.Fatalf("[FATAL] Erro ao conectar ao banco de dados: %v", err)
	}
	defer dbDriver.Close()

	if err := dbDriver.InitSchema(); err != nil {
		log.Fatalf("[FATAL] Erro ao inicializar esquema do banco: %v", err)
	}

	redisClient := connectRedis(cfg)
	if redisClient != nil {
		defer redisClient.Close()
	}

	searchClient := connectSearch(cfg)

	pipeline := etl.NewPipeline(cfg, dbDriver, redisClient, searchClient)

	if cfg.RunOnce {
		log.Println("[INFO] Modo --once ativado. Executando o pipeline uma única vez...")
		if err := pipeline.Run(); err != nil {
			log.Printf("[WARNING] Ocorreu uma falha no pipeline: %v", err)
		}
		log.Println("[INFO] Pipeline concluído. Encerrando aplicação.")
		os.Exit(0)
	}

	// Every ETL execution — boot check, cron tick, manual dashboard/API
	// trigger — goes through the RunManager, which owns the run lifecycle
	// (queued → running → success/failed), refuses concurrent runs with a
	// distinguishable answer, and drains gracefully on shutdown.
	runManager := etl.NewRunManager(pipeline.Run)

	// Launch HTTP API Server + Web Dashboard in background Goroutine (Imediato)
	apiServer := api.NewServer(cfg, dbDriver, runManager, redisClient, searchClient)
	go func() {
		if err := apiServer.Start(); err != nil {
			log.Fatalf("[FATAL] Erro no servidor HTTP API: %v", err)
		}
	}()

	// Execute initial check/pipeline run on startup in background
	go func() {
		if _, err := runManager.Trigger(etl.TriggerBoot); err != nil {
			log.Printf("[WARNING] Verificação inicial do pipeline não iniciada: %v", err)
		}
	}()

	// If Meilisearch is configured, sync it once at boot too — not just
	// after Run() loads new data — so enabling it on a deployment that
	// already has fully-loaded data populates the index immediately instead
	// of waiting for next month's new files.
	if searchClient != nil {
		go pipeline.SyncSearchIndex()
	}

	// Start Cron scheduler daemon (blocks main thread until interrupt signal)
	cronScheduler := scheduler.NewScheduler(cfg, runManager)
	if err := cronScheduler.Start(); err != nil {
		log.Fatalf("[FATAL] Erro ao iniciar agendador: %v", err)
	}

	// Graceful shutdown sequence, in order:
	//  1. Stop accepting new ETL triggers (API starts answering 503).
	//  2. Wait for the in-flight run (if any) to reach its terminal state,
	//     up to SHUTDOWN_TIMEOUT_SECONDS.
	//  3. Close the dashboard's live-log (SSE) connections and the HTTP
	//     server, then exit.
	log.Println("[Shutdown] Sinal de desligamento recebido. Novas execuções do ETL não serão aceitas.")
	runManager.BeginShutdown()

	log.Printf("[Shutdown] Aguardando execução em andamento finalizar (timeout: %v)...", cfg.ShutdownTimeout)
	if runManager.Wait(cfg.ShutdownTimeout) {
		log.Println("[Shutdown] Nenhuma execução do ETL pendente.")
	} else {
		log.Printf("[Shutdown] Timeout de %v esgotado com execução ainda em andamento — encerrando mesmo assim. Os arquivos já importados continuam registrados no banco; a próxima execução retoma o restante.", cfg.ShutdownTimeout)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := apiServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("[Shutdown] Warning ao encerrar servidor HTTP: %v", err)
	}
	log.Println("[Shutdown] Encerramento concluído.")
}
