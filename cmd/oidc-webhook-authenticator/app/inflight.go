// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"net/http"
	"sync"
)

// inFlightTracker counts the requests currently being handled by the
// authentication endpoint so that shutdown can wait for them to drain without
// relying on http.Server.Shutdown, which closes the listener immediately and
// would make new requests fail with a connection error instead of the required
// 503 response.
type inFlightTracker struct {
	mu      sync.Mutex
	cond    *sync.Cond
	counter int
}

func newInFlightTracker() *inFlightTracker {
	t := &inFlightTracker{}
	t.cond = sync.NewCond(&t.mu)
	return t
}

// track wraps next and counts every request it handles while it is running.
func (t *inFlightTracker) track(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.mu.Lock()
		t.counter++
		t.mu.Unlock()

		defer func() {
			t.mu.Lock()
			t.counter--
			if t.counter == 0 {
				// Wake up a shutdown that is waiting for the drain.
				t.cond.Broadcast()
			}
			t.mu.Unlock()
		}()

		next.ServeHTTP(w, r)
	})
}

// Drained returns a channel that is closed as soon as no tracked request is in
// flight anymore. When nothing is in flight the returned channel is already
// closed. The helper goroutine returns as soon as the drain condition is met,
// so no goroutine lingers after a normal shutdown.
func (t *inFlightTracker) Drained() <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		for t.counter > 0 {
			t.cond.Wait()
		}
		close(ch)
	}()
	return ch
}

// InFlight reports how many requests are currently being handled.
func (t *inFlightTracker) InFlight() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.counter
}
