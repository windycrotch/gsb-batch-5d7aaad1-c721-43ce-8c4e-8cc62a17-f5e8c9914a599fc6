// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package lifecycle

import (
	"sync"
	"testing"
)

func TestGateStartsOpenAndCloses(t *testing.T) {
	g := NewGate()
	if g.ShuttingDown() {
		t.Fatal("new gate must not report shutdown")
	}

	g.MarkShuttingDown()
	if !g.ShuttingDown() {
		t.Fatal("gate must report shutdown after MarkShuttingDown")
	}

	// Repeated marks must be safe and keep the gate closed.
	g.MarkShuttingDown()
	if !g.ShuttingDown() {
		t.Fatal("gate must stay shut down")
	}
}

func TestNilGateIsSafeAndNeverShuttingDown(t *testing.T) {
	var g *Gate
	if g.ShuttingDown() {
		t.Fatal("nil gate must never report shutdown")
	}
	g.MarkShuttingDown() // must not panic
}

func TestGateConcurrentMarkAndRead(t *testing.T) {
	g := NewGate()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			g.MarkShuttingDown()
		}()
		go func() {
			defer wg.Done()
			_ = g.ShuttingDown()
		}()
	}
	wg.Wait()
	if !g.ShuttingDown() {
		t.Fatal("gate must be shut down after concurrent marks")
	}
}
