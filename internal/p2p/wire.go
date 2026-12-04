// Package p2p is imece's network layer: a libp2p host
// that finds members on the public IPFS network, reaches them directly, and
// serves imece's HTTP peer API on streams only to peers that proved the
// network's secret on a direct connection.
//
// This file holds what goes on the wire and must not change silently: the
// secret's text form, the HKDF labels, the protocol IDs and the layout of a
// handshake proof. testdata/vectors pins them.
package p2p

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"golang.org/x/crypto/hkdf"

	"imece/internal/identity"
)

// Protocol IDs.
const (
	AuthProtocol protocol.ID = "/imece/auth/1" // proving the secret
	HTTPProtocol protocol.ID = "/imece/http/2" // the peer API, HTTP/1.1 on a stream
)

// HKDF labels; each derives a different 32-byte key from the secret.
const (
	LabelNetworkID  = "imece/v2 network id"     // shown to people; identifies, does not admit
	LabelRendezvous = "imece/v2 rendezvous key" // where members meet on the DHT
	LabelAuth       = "imece/v2 auth key"       // the handshake
	LabelLAN        = "imece/v2 lan name"       // the mDNS service name
)

// SecretPrefix starts a secret's text form.
const SecretPrefix = "imece-secret-v2:"

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// Secret is a network's 256-bit secret. Whoever holds it is a member.
type Secret [32]byte

// NewSecret makes a random secret.
func NewSecret() (Secret, error) {
	var s Secret
	_, err := rand.Read(s[:])
	return s, err
}

// String is the secret's text form: the prefix and lower-case base32.
func (s Secret) String() string { return SecretPrefix + strings.ToLower(b32.EncodeToString(s[:])) }

// ParseSecret reads a secret's text form; surrounding space is ignored.
func ParseSecret(text string) (Secret, error) {
	var s Secret
	enc, ok := strings.CutPrefix(strings.TrimSpace(text), SecretPrefix)
	if !ok {
		return s, errors.New("p2p: a secret starts with " + SecretPrefix)
	}
	raw, err := b32.DecodeString(strings.ToUpper(enc))
	if err != nil || len(raw) != len(s) {
		return s, errors.New("p2p: not a valid secret")
	}
	copy(s[:], raw)
	return s, nil
}

// Derive is HKDF-SHA256 of the secret, no salt, with the label as info.
func (s Secret) Derive(label string) []byte {
	out := make([]byte, 32)
	if _, err := io.ReadFull(hkdf.New(sha256.New, s[:], nil, []byte(label)), out); err != nil {
		panic(err) // 32 bytes from HKDF-SHA256 cannot fail
	}
	return out
}

// NetworkID is the short hex form of the network id, for people.
func (s Secret) NetworkID() string { return hex.EncodeToString(s.Derive(LabelNetworkID))[:16] }

// Rendezvous is the DHT namespace members advertise and look up.
func (s Secret) Rendezvous() string { return hex.EncodeToString(s.Derive(LabelRendezvous)) }

// LANName is the mDNS service name of the network.
func (s Secret) LANName() string { return "imece-" + hex.EncodeToString(s.Derive(LabelLAN))[:16] }

// Roles in the handshake.
const (
	RoleInitiator = "initiator"
	RoleResponder = "responder"
)

// NonceSize is the size of each side's handshake nonce.
const NonceSize = 32

// Proof is one side's proof of the secret: HMAC-SHA256 with the auth key over
// the protocol ID, the role, both peer IDs (as the libp2p channel
// authenticated them) and both nonces, each field preceded by its length as a
// big-endian uint16.
func Proof(authKey []byte, role string, initiator, responder peer.ID, initiatorNonce, responderNonce []byte) []byte {
	m := hmac.New(sha256.New, authKey)
	for _, field := range [][]byte{[]byte(AuthProtocol), []byte(role), []byte(initiator), []byte(responder), initiatorNonce, responderNonce} {
		var n [2]byte
		binary.BigEndian.PutUint16(n[:], uint16(len(field)))
		m.Write(n[:])
		m.Write(field)
	}
	return m.Sum(nil)
}

// KeyOf is the imece key of a peer: the Ed25519 key its peer ID holds. Any
// other kind of key is refused.
func KeyOf(p peer.ID) (identity.PublicKey, error) {
	pub, err := p.ExtractPublicKey()
	if err != nil {
		return "", fmt.Errorf("p2p: peer %s: %w", p, err)
	}
	if pub.Type() != crypto.Ed25519 {
		return "", fmt.Errorf("p2p: peer %s does not use an Ed25519 key", p)
	}
	raw, err := pub.Raw()
	if err != nil {
		return "", err
	}
	return identity.FromEd(raw), nil
}

// PeerOf is the peer ID of an imece key.
func PeerOf(k identity.PublicKey) (peer.ID, error) {
	raw, err := k.Bytes()
	if err != nil {
		return "", err
	}
	pub, err := crypto.UnmarshalEd25519PublicKey(raw)
	if err != nil {
		return "", err
	}
	return peer.IDFromPublicKey(pub)
}

// PrivKey is the libp2p form of a node key.
func PrivKey(k *identity.Key) (crypto.PrivKey, error) {
	return crypto.UnmarshalEd25519PrivateKey(k.Private())
}
