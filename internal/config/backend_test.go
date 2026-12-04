package config

// The real runtime registry for config tests: runner.runtime defaults to
// sysbox-runc, which must be registered (rfc GHA-022). Importing the backend
// package only registers it; no Docker daemon is contacted.
import (
	_ "github.com/bigbadbyte/runbox/internal/runtime/docker"
	_ "github.com/bigbadbyte/runbox/internal/runtime/host"
)
