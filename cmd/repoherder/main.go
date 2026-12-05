// Command repoherder runs the RepoHerder web server and sync scheduler.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/desynkro/repoherder/internal/config"
	"github.com/desynkro/repoherder/internal/gitops"
	"github.com/desynkro/repoherder/internal/scheduler"
	"github.com/desynkro/repoherder/internal/store"
	"github.com/desynkro/repoherder/internal/web"
)

func main() {
	if os.Getenv("REPOHERDER_ASKPASS") == "1" {
		askPass()
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "repoherder:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}

	// Create the writable directories before opening the log file so a
	// permission problem points at ./data rather than at a missing logger.
	if err := prepareDirectories(cfg); err != nil {
		return err
	}

	logger, closeLog, err := newLogger(cfg.DataDir)
	if err != nil {
		return err
	}
	defer closeLog()

	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}

	runner := gitops.New("git", cfg.GitTimeout, credentialsForRunner(cfg), "https")
	worker := scheduler.New(st, runner, cfg.CheckInterval, cfg.GitTimeout, cfg.MaxConcurrent, logger)
	if err := worker.Recover(); err != nil {
		return fmt.Errorf("recover stale sync state: %w", err)
	}

	server := web.New(cfg, st, worker, runner, runner, logger)
	httpServer := &http.Server{
		Addr:              cfg.Addr,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go worker.Run(ctx)

	serverError := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", cfg.Addr, "data", cfg.DataDir, "version", web.Version)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverError <- err
		}
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutdown requested")
	case err := <-serverError:
		stop()
		// Stop scheduler work before the HTTP server so no new clones start
		// while requests are being drained.
		worker.Shutdown(gitShutdownGrace(cfg.GitTimeout))
		return fmt.Errorf("http server: %w", err)
	}

	// Stop accepting new sync work and settle what is already running. Git
	// operations are bound to the scheduler context, so a long clone is
	// cancelled rather than orphaned; startup recovery reconciles anything the
	// cancellation leaves behind.
	worker.Shutdown(gitShutdownGrace(cfg.GitTimeout))

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown http server: %w", err)
	}
	return nil
}

// gitShutdownGrace gives in-flight git operations time to finish their current
// step before they are cancelled. It is never below five seconds and never
// above a minute.
func gitShutdownGrace(gitTimeout time.Duration) time.Duration {
	grace := gitTimeout
	if grace < 5*time.Second {
		grace = 5 * time.Second
	}
	if grace > time.Minute {
		grace = time.Minute
	}
	return grace
}

func prepareDirectories(cfg config.Config) error {
	for _, directory := range []string{
		cfg.DataDir,
		filepath.Join(cfg.DataDir, "logs"),
		filepath.Join(cfg.DataDir, "tmp"),
		filepath.Join(cfg.DataDir, "home"),
	} {
		if err := os.MkdirAll(directory, 0700); err != nil {
			return fmt.Errorf("create %s: %w (check that ./data is owned by PUID:PGID)", directory, err)
		}
	}

	// Git and Go's temporary files stay inside the project by default.
	if err := os.Setenv("TMPDIR", filepath.Join(cfg.DataDir, "tmp")); err != nil {
		return fmt.Errorf("set TMPDIR: %w", err)
	}
	if os.Getenv("HOME") == "" {
		if err := os.Setenv("HOME", filepath.Join(cfg.DataDir, "home")); err != nil {
			return fmt.Errorf("set HOME: %w", err)
		}
	}

	for index, root := range cfg.Roots {
		info, err := os.Lstat(root.Path)
		if errors.Is(err, os.ErrNotExist) {
			if index == 0 {
				if err := os.MkdirAll(root.Path, 0755); err != nil {
					return fmt.Errorf("create default storage root %s: %w", root.Path, err)
				}
				continue
			}
			return fmt.Errorf("storage root %s does not exist; mount it or remove it from REPOHERDER_ROOTS", root.Path)
		}
		if err != nil {
			return fmt.Errorf("inspect storage root %s: %w", root.Path, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("storage root %s is a symlink; use the real path", root.Path)
		}
		if !info.IsDir() {
			return fmt.Errorf("storage root %s is not a directory", root.Path)
		}
	}
	return nil
}

func newLogger(dataDir string) (*slog.Logger, func(), error) {
	logDirectory := filepath.Join(dataDir, "logs")
	if err := os.MkdirAll(logDirectory, 0700); err != nil {
		return nil, nil, fmt.Errorf("create log directory: %w", err)
	}

	logPath := filepath.Join(logDirectory, "repoherder.log")
	if info, err := os.Stat(logPath); err == nil && info.Size() > 5<<20 {
		_ = os.Remove(logPath + ".1")
		_ = os.Rename(logPath, logPath+".1")
	}

	file, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, nil, fmt.Errorf("open log file: %w", err)
	}

	writer := io.MultiWriter(os.Stdout, file)
	logger := slog.New(slog.NewTextHandler(writer, &slog.HandlerOptions{Level: slog.LevelInfo}))
	return logger, func() { _ = file.Close() }, nil
}

func askPass() {
	prompt := strings.Join(os.Args[1:], " ")
	credentials := gitops.DecodeCredentials(os.Getenv("REPOHERDER_CREDENTIALS"))
	fmt.Print(gitops.Answer(prompt, credentials))
}

func credentialsForRunner(cfg config.Config) map[string]gitops.Credential {
	if len(cfg.HostCredentials) == 0 {
		return nil
	}
	credentials := make(map[string]gitops.Credential, len(cfg.HostCredentials))
	for host, credential := range cfg.HostCredentials {
		credentials[host] = gitops.Credential{
			Username: credential.Username,
			Token:    credential.Token,
		}
	}
	return credentials
}
