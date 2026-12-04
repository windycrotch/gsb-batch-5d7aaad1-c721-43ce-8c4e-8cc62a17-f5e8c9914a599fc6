package scheduler

import (
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/leandronunes07/cnpj-rfb/pkg/config"
	"github.com/leandronunes07/cnpj-rfb/pkg/etl"
	"github.com/robfig/cron/v3"
)

type Scheduler struct {
	cfg        *config.Config
	runManager *etl.RunManager
	cron       *cron.Cron
}

func NewScheduler(cfg *config.Config, runManager *etl.RunManager) *Scheduler {
	return &Scheduler{
		cfg:        cfg,
		runManager: runManager,
		cron:       cron.New(),
	}
}

// Start launches the cron daemon and blocks until an interrupt signal
// arrives. The daily job goes through the RunManager like every other
// trigger, so a cron tick that lands while a manual/boot run is still
// active gets a distinguishable refusal instead of spawning a parallel
// download/import.
func (s *Scheduler) Start() error {
	log.Printf("[Scheduler] Configurando agendador diário com expressão cron: '%s'", s.cfg.CronSchedule)

	_, err := s.cron.AddFunc(s.cfg.CronSchedule, func() {
		log.Println("[Scheduler] Executando rotina diária agendada da Receita Federal...")
		if _, err := s.runManager.Trigger(etl.TriggerCron); err != nil {
			log.Printf("[Scheduler] Rotina agendada não iniciada: %v", err)
		}
	})
	if err != nil {
		return err
	}

	s.cron.Start()
	log.Println("[Scheduler] Agendador iniciado com sucesso. Aguardando próximas execuções...")

	// Listen for interrupt signals to shutdown gracefully
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	log.Println("[Scheduler] Encerrando agendador gracefully...")
	// Stop() prevents new cron firings; a run already in flight is owned by
	// the RunManager, which main drains after Start returns.
	s.cron.Stop()
	return nil
}
