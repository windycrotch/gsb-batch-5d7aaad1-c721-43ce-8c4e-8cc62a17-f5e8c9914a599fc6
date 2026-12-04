package p2p

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

// ErrNotMember is a peer that has not proved the secret to this node.
var ErrNotMember = errors.New("p2p: the peer has not proved the network's secret")

// ErrNoDirectPath is a peer this node reaches only through a relay: imece
// traffic never crosses one, so the two cannot work together for now.
var ErrNoDirectPath = errors.New("p2p: no direct connection to the peer (hole punching did not succeed)")

// handshakeTimeout bounds one handshake.
const handshakeTimeout = 15 * time.Second

// Auth runs /imece/auth/1 and remembers which peers proved the secret.
type Auth struct {
	h   host.Host
	key []byte

	// Refuse, when set, is asked before a handshake is answered; a peer it
	// refuses gets a reset (for limiting failed handshakes per address).
	Refuse func(network.Conn) bool
	// Failed, when set, hears of every failed handshake.
	Failed func(network.Conn)
	// Proved, when set, hears of every peer that proved the secret.
	Proved func(peer.ID)

	mu      sync.Mutex
	members map[peer.ID]bool
}

// NewAuth sets up the handshake on h with the secret's auth key.
func NewAuth(h host.Host, s Secret) *Auth {
	a := &Auth{h: h, key: s.Derive(LabelAuth), members: map[peer.ID]bool{}}
	h.SetStreamHandler(AuthProtocol, a.respond)
	return a
}

// Close stops answering handshakes.
func (a *Auth) Close() { a.h.RemoveStreamHandler(AuthProtocol) }

// Has says whether the peer proved the secret.
func (a *Auth) Has(p peer.ID) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.members[p]
}

func (a *Auth) mark(p peer.ID) {
	a.mu.Lock()
	a.members[p] = true
	a.mu.Unlock()
	a.h.ConnManager().Protect(p, "imece-member") // members are not trimmed for DHT traffic
	if a.Proved != nil {
		a.Proved(p)
	}
}

func (a *Auth) fail(c network.Conn) {
	if a.Failed != nil {
		a.Failed(c)
	}
}

// Allowed is the gate of every imece stream: a direct connection to a peer
// that proved the secret.
func (a *Auth) Allowed(c network.Conn) bool {
	return !c.Stat().Limited && a.Has(c.RemotePeer())
}

// respond is the responder's side. The initiator proves first, so a peer
// without the secret learns nothing it could test guesses against.
func (a *Auth) respond(s network.Stream) {
	c := s.Conn()
	if c.Stat().Limited || (a.Refuse != nil && a.Refuse(c)) {
		s.Reset()
		return
	}
	_ = s.SetDeadline(time.Now().Add(handshakeTimeout))
	ni := make([]byte, NonceSize)
	if _, err := io.ReadFull(s, ni); err != nil {
		s.Reset()
		return
	}
	nr := make([]byte, NonceSize)
	if _, err := rand.Read(nr); err != nil {
		s.Reset()
		return
	}
	if _, err := s.Write(nr); err != nil {
		s.Reset()
		return
	}
	got := make([]byte, 32)
	if _, err := io.ReadFull(s, got); err != nil || !hmac.Equal(got, Proof(a.key, RoleInitiator, c.RemotePeer(), c.LocalPeer(), ni, nr)) {
		a.fail(c)
		s.Reset()
		return
	}
	// Marked before answering: once the initiator has our proof it may open
	// an imece stream at once, and the gate must already let it in.
	a.mark(c.RemotePeer())
	if _, err := s.Write(Proof(a.key, RoleResponder, c.RemotePeer(), c.LocalPeer(), ni, nr)); err != nil {
		s.Reset()
		return
	}
	s.Close()
}

// Prove runs the handshake as the initiator on a direct connection to p.
// Both sides end up knowing that the other holds the secret.
func (a *Auth) Prove(ctx context.Context, p peer.ID) error {
	if a.Has(p) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	s, err := a.h.NewStream(ctx, p, AuthProtocol) // no limited connections: the handshake is direct only
	if err != nil {
		return err
	}
	defer s.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = s.SetDeadline(dl)
	}
	ni := make([]byte, NonceSize)
	if _, err := rand.Read(ni); err != nil {
		s.Reset()
		return err
	}
	if _, err := s.Write(ni); err != nil {
		s.Reset()
		return err
	}
	nr := make([]byte, NonceSize)
	if _, err := io.ReadFull(s, nr); err != nil {
		s.Reset()
		return fmt.Errorf("p2p: handshake with %s: %w", p, err)
	}
	if _, err := s.Write(Proof(a.key, RoleInitiator, a.h.ID(), p, ni, nr)); err != nil {
		s.Reset()
		return err
	}
	got := make([]byte, 32)
	if _, err := io.ReadFull(s, got); err != nil {
		s.Reset()
		a.fail(s.Conn())
		return fmt.Errorf("%w (%s did not prove it)", ErrNotMember, p)
	}
	if !hmac.Equal(got, Proof(a.key, RoleResponder, a.h.ID(), p, ni, nr)) {
		s.Reset()
		a.fail(s.Conn())
		return fmt.Errorf("%w (%s gave a wrong proof)", ErrNotMember, p)
	}
	a.mark(p)
	return nil
}
