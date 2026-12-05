package server

import (
	"errors"
	"sync"
	"sync/atomic"

	"github.com/singchia/geminio/conn"
	"github.com/singchia/geminio/delegate"
	"github.com/singchia/geminio/packet"
	"github.com/singchia/geminio/pkg/id"
)

// ErrClientIDConflict is returned in the connection handshake when a
// reconnecting client asks for a ClientID that a still-live session holds.
// The conn layer rejects the handshake and tears the new connection down;
// the live session is never disturbed, so late data from the stale
// connection can never be routed under a reused identity.
var ErrClientIDConflict = errors.New("clientID is already held by a live session")

// listenerDelegate is the conn-layer ServerConnDelegate installed for every
// session accepted through one listener. It owns two guarantees:
//
//  1. ClientID uniqueness across the listener's live sessions, by combining
//     the listener-wide IDFactory with the sessionRegistry;
//  2. exactly-once offline handling: a session that never finished the
//     handshake cannot fire ConnOffline, and a finished session fires the
//     user-facing offline callback and releases its ID exactly once, even
//     though teardown paths can race (read failure, heartbeat timeout,
//     explicit Close on both sides).
//
// All optional user delegate calls are forwarded to inner when non-nil.
type listenerDelegate struct {
	inner    delegate.ServerDelegate
	factory  id.IDFactory
	registry *sessionRegistry

	// registered is 0 before the connection has a registry entry and 1
	// afterwards. It makes the (online-error, offline) pair idempotent.
	registered atomic.Uint32
	// registeredID caches the claimed ClientID so every rollback path
	// releases the same entry.
	registeredID atomic.Uint64
	// offlineOnce collapses concurrent teardown into one user callback.
	offlineOnce sync.Once
}

var _ conn.ServerConnDelegate = (*listenerDelegate)(nil)

// reserve claims clientID in the shared registry exactly once per session.
func (dlgt *listenerDelegate) reserve(clientID uint64) error {
	if clientID == packet.ClientIDNull {
		return errors.New("invalid clientID 0")
	}
	if !dlgt.registry.reserve(clientID, "") {
		return ErrClientIDConflict
	}
	dlgt.registeredID.Store(clientID)
	dlgt.registered.Store(1)
	return nil
}

// releaseRegistered removes the registry entry at most once. Both a failed
// ConnOnline rollback and the final ConnOffline may reach it.
func (dlgt *listenerDelegate) releaseRegistered() {
	if dlgt.registered.CompareAndSwap(1, 0) {
		dlgt.registry.release(dlgt.registeredID.Load())
	}
}

// GetClientID serves the auto-allocate path (ConnPacket with
// ClientIDAcquire=true). A user delegate that returns a non-zero ID keeps
// full control of ID policy; a zero return falls through to the
// listener-wide factory. The chosen ID is reserved in the registry before
// the conn layer proceeds, and the conn layer re-validates it through the
// claim hook on its fallback path.
func (dlgt *listenerDelegate) GetClientID(wantedID uint64, meta []byte) (uint64, error) {
	if dlgt.inner != nil {
		newID, err := dlgt.inner.GetClientID(wantedID, meta)
		if err != nil {
			return 0, err
		}
		if newID != 0 {
			if err := dlgt.reserve(newID); err != nil {
				return 0, err
			}
			return newID, nil
		}
	}
	newID := dlgt.factory.GetID()
	if err := dlgt.reserve(newID); err != nil {
		return 0, err
	}
	return newID, nil
}

// claim is wired to conn.OptionServerConnClaimFunc. It validates a
// client-demanded fixed ID (ClientIDAcquire=false) against the registry,
// and also re-checks IDs produced by the conn layer's own factory
// fallback. An ID already reserved by this very session is treated as
// success so the two auto-allocate paths cannot reject each other.
func (dlgt *listenerDelegate) claim(clientID uint64, _ []byte) (uint64, error) {
	if dlgt.registered.Load() == 1 && dlgt.registeredID.Load() == clientID {
		return clientID, nil
	}
	if err := dlgt.reserve(clientID); err != nil {
		return 0, err
	}
	return clientID, nil
}

func (dlgt *listenerDelegate) ConnOnline(c delegate.ConnDescriber) error {
	if dlgt.inner != nil {
		if err := dlgt.inner.ConnOnline(c); err != nil {
			// Roll back the reservation immediately so a reconnecting peer
			// is not blocked by a session that never came online.
			dlgt.releaseRegistered()
			return err
		}
	}
	return nil
}

func (dlgt *listenerDelegate) ConnOffline(c delegate.ConnDescriber) error {
	var err error
	dlgt.offlineOnce.Do(func() {
		if dlgt.inner != nil {
			err = dlgt.inner.ConnOffline(c)
		}
		dlgt.releaseRegistered()
	})
	return err
}

func (dlgt *listenerDelegate) Heartbeat(c delegate.ConnDescriber) error {
	if dlgt.inner != nil {
		return dlgt.inner.Heartbeat(c)
	}
	return nil
}

// Dialogue and application layer events pass through unchanged; the
// listener delegate only mediates connection-layer identity.
func (dlgt *listenerDelegate) DialogueOnline(d delegate.DialogueDescriber) error {
	if dlgt.inner != nil {
		return dlgt.inner.DialogueOnline(d)
	}
	return nil
}

func (dlgt *listenerDelegate) DialogueOffline(d delegate.DialogueDescriber) error {
	if dlgt.inner != nil {
		return dlgt.inner.DialogueOffline(d)
	}
	return nil
}

func (dlgt *listenerDelegate) RemoteRegistration(method string, clientID uint64, streamID uint64) {
	if dlgt.inner != nil {
		dlgt.inner.RemoteRegistration(method, clientID, streamID)
	}
}
