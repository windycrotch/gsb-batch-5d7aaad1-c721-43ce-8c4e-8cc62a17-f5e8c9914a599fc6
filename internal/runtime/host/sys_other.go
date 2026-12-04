//go:build !linux

package host

import "errors"

var errLinuxOnly = errors.New("runtime host needs Linux")

// HostSys is unavailable outside Linux (config rejects runtime host there).
type HostSys struct{}

// MountOverlay is unavailable outside Linux.
func (HostSys) MountOverlay(string, string, string, string) error { return errLinuxOnly }

// Unmount is unavailable outside Linux.
func (HostSys) Unmount(string) error { return errLinuxOnly }

// StartUnit is unavailable outside Linux.
func (HostSys) StartUnit(Unit) (int, error) { return 0, errLinuxOnly }

// StopUnit is unavailable outside Linux.
func (HostSys) StopUnit(string) error { return errLinuxOnly }

// UnitActive is false outside Linux.
func (HostSys) UnitActive(string) bool { return false }

// Check fails outside Linux.
func (HostSys) Check() error { return errLinuxOnly }

// Helper is unavailable outside Linux.
func Helper([]string) int { return 70 }
