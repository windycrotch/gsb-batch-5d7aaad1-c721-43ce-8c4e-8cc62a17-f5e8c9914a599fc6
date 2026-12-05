package server

import (
	"sync"
)

// sessionRegistry tracks the ClientIDs of every live session owned by one
// listener. It is the single authority that decides whether a reconnecting
// client may take a given ID:
//
//   - auto-allocated IDs are drawn from the listener-wide factory and never
//     collide with a still-live session;
//   - client-demanded IDs are rejected while a live session still holds them,
//     so a stale connection cannot masquerade as the new one and late data
//     from the old connection can never be routed under the new identity.
//
// An entry is removed only when the owning connection's offline callback
// fires, i.e. after its protocol loop has fully torn down.
type sessionRegistry struct {
	mtx sync.RWMutex
	// live maps an in-use ClientID to the remote address that owns it,
	// which keeps collision diagnostics actionable.
	live map[uint64]string
}

func newSessionRegistry() *sessionRegistry {
	return &sessionRegistry{live: make(map[uint64]string)}
}

// reserve claims clientID for remote. It returns false when a live session
// already holds the ID.
func (r *sessionRegistry) reserve(clientID uint64, remote string) bool {
	r.mtx.Lock()
	defer r.mtx.Unlock()
	if _, ok := r.live[clientID]; ok {
		return false
	}
	r.live[clientID] = remote
	return true
}

// release frees a previously reserved ID. Releasing an ID that was never
// reserved, or that has already been released, is a no-op.
func (r *sessionRegistry) release(clientID uint64) {
	r.mtx.Lock()
	delete(r.live, clientID)
	r.mtx.Unlock()
}
