//go:build !windows

package main

import (
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/reugn/auth-server/internal/http"
)

// watchReloadSignal registers a SIGHUP handler that triggers an immediate
// white-list reload from the configuration file. Reload failures are logged
// inside Server.ReloadWhiteList and the previous white list keeps serving.
// The periodic file poller remains active as a cross-platform fallback.
func watchReloadSignal(server *http.Server) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGHUP)
	go func() {
		for range signals {
			slog.Info("Received SIGHUP; reloading white list from configuration")
			if err := server.ReloadWhiteList(); err != nil {
				slog.Error("White-list reload triggered by SIGHUP failed", "error", err)
			}
		}
	}()
}
