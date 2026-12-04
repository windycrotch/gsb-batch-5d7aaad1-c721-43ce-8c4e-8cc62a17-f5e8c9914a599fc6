//go:build windows

package main

import "github.com/reugn/auth-server/internal/http"

// watchReloadSignal is a no-op on Windows, where SIGHUP is not delivered.
// White-list hot reload is provided by the periodic configuration file
// poller started by the HTTP server.
func watchReloadSignal(_ *http.Server) {}
