//go:build !linux

package main

import (
	"os"

	"github.com/bigbadbyte/runbox/internal/config"
)

// hostHelper: no privilege separation off Linux (user: is Linux only).
func hostHelper(*config.Resolved) func(*os.File) error { return nil }

// useHelper: nothing off Linux.
func useHelper() {}
