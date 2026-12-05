// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

// Package lifecycle contains primitives shared between the serving layer and the
// controllers to coordinate the process lifecycle.
package lifecycle

import "sync/atomic"

// Gate allows a process to mark itself as shutting down. Components that must
// reject new work or stop publishing changes once shutdown starts can observe
// the gate concurrently without taking locks.
type Gate struct {
	shuttingDown atomic.Bool
}

// NewGate returns a ready-to-use [Gate].
func NewGate() *Gate {
	return &Gate{}
}

// MarkShuttingDown flips the gate to the shutting-down state. It is safe to
// call multiple times and concurrently with [Gate.ShuttingDown].
func (g *Gate) MarkShuttingDown() {
	if g == nil {
		return
	}
	g.shuttingDown.Store(true)
}

// ShuttingDown reports whether shutdown has been initiated.
func (g *Gate) ShuttingDown() bool {
	if g == nil {
		return false
	}
	return g.shuttingDown.Load()
}
