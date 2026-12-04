//go:build !linux

// Package privdrop: privilege drop is Linux only (rfc GHA-009).
package privdrop

import (
	"errors"
	"github.com/bigbadbyte/runbox/internal/brand"
	"os"
)

// EnvChild marks the re-executed, unprivileged child.
const EnvChild = brand.EnvPrefix + "DROPPED"

// VolumeCaps is empty off Linux (no per-job volumes there).
var VolumeCaps []uintptr

// CloneCaps is empty off Linux (no cloned volumes there).
var CloneCaps []uintptr

// IsChild is always false off Linux.
func IsChild() bool { return false }

// Exec is unsupported off Linux.
func Exec(string, []uintptr, ...string) (int, error) {
	return 0, errors.New("user: is only supported on Linux")
}

// Current is unsupported off Linux.
func Current() (uint64, error) { return 0, errors.New("unsupported") }

// Names is empty off Linux.
func Names(uint64) []string { return nil }

// Target is unsupported off Linux.
func Target(string) (uint32, uint32, []uint32, error) {
	return 0, 0, nil, errors.New("user: is only supported on Linux")
}

// Bounding is unsupported off Linux.
func Bounding() (uint64, error) { return 0, errors.New("unsupported") }

// ExecServe is unsupported off Linux.
func ExecServe(string, []uintptr, func(*os.File) error, ...string) (int, error) {
	return 0, errors.New("user: is only supported on Linux")
}

// ExecWith is unsupported off Linux.
func ExecWith(string, []uintptr, func(*os.File) error, func(func(os.Signal) error), ...string) (int, error) {
	return 0, errors.New("user: is only supported on Linux")
}

// LockDownChild is a no-op off Linux.
func LockDownChild() error { return nil }
