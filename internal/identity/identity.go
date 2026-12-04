// Package identity holds a node's Ed25519 key and the signed envelope every
// durable protocol object travels in.
package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// PublicKey is an Ed25519 public key, base64url without padding. It is the
// node's identity on the wire; names are only labels.
type PublicKey string

// FromEd encodes a raw public key.
func FromEd(pub ed25519.PublicKey) PublicKey {
	return PublicKey(base64.RawURLEncoding.EncodeToString(pub))
}

// Bytes decodes the key and checks its length.
func (p PublicKey) Bytes() (ed25519.PublicKey, error) {
	b, err := base64.RawURLEncoding.DecodeString(string(p))
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("identity: bad public key %q", string(p))
	}
	return ed25519.PublicKey(b), nil
}

// Short is a 16 hex digit fingerprint for people to read.
func (p PublicKey) Short() string {
	sum := sha256.Sum256([]byte(p))
	return hex.EncodeToString(sum[:8])
}

// Key is a node's private key.
type Key struct{ priv ed25519.PrivateKey }

// Generate makes a new key.
func Generate() (*Key, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &Key{priv: priv}, nil
}

// FromSeed makes the key of a 32-byte Ed25519 seed. Keys are made from
// random seeds; fixed seeds are for test vectors.
func FromSeed(seed []byte) (*Key, error) {
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("identity: a seed is %d bytes, got %d", ed25519.SeedSize, len(seed))
	}
	return &Key{priv: ed25519.NewKeyFromSeed(seed)}, nil
}

// Load reads a key file: the base64 seed on one line.
func Load(path string) (*Key, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("identity: %s is not a key file", path)
	}
	return &Key{priv: ed25519.NewKeyFromSeed(seed)}, nil
}

// Save writes the key file, readable by its owner only. It refuses to
// overwrite an existing file.
func (k *Key) Save(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(base64.StdEncoding.EncodeToString(k.priv.Seed()) + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		// O_EXCL made this file, so it holds no other key. An empty or
		// partial key file left behind (a full disk, say) would stop every
		// later Save at this path.
		if rerr := os.Remove(path); rerr != nil {
			err = errors.Join(err, rerr)
		}
	}
	return err
}

// Public is the key's public half.
func (k *Key) Public() PublicKey {
	pub, _ := k.priv.Public().(ed25519.PublicKey)
	return FromEd(pub)
}

// Private exposes the raw key for the TLS stack.
func (k *Key) Private() ed25519.PrivateKey { return k.priv }

// Envelope is a signed object. The signature covers the exact payload bytes,
// so a reader never has to re-serialise JSON to verify it.
type Envelope struct {
	Type    string    `json:"type"`
	Payload string    `json:"payload"` // base64 (standard, padded) of the JSON payload
	Key     PublicKey `json:"key"`
	Sig     string    `json:"sig"` // base64 of the Ed25519 signature
}

// signingInput separates domains: a signature for one type never verifies as
// another.
func signingInput(typ string, payload []byte) []byte {
	out := make([]byte, 0, len(typ)+len(payload)+16)
	out = append(out, "imece/v1\n"...)
	out = append(out, typ...)
	out = append(out, '\n')
	return append(out, payload...)
}

// Seal serialises v and signs it as typ.
func (k *Key) Seal(typ string, v any) (Envelope, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return Envelope{}, err
	}
	sig := ed25519.Sign(k.priv, signingInput(typ, payload))
	return Envelope{
		Type:    typ,
		Payload: base64.StdEncoding.EncodeToString(payload),
		Key:     k.Public(),
		Sig:     base64.StdEncoding.EncodeToString(sig),
	}, nil
}

// ErrSignature is returned for an envelope whose signature does not verify.
var ErrSignature = errors.New("identity: bad signature")

// Open verifies the signature against the envelope's own key and decodes the
// payload into v. The caller decides whether that key was allowed to sign.
func (e Envelope) Open(typ string, v any) error {
	if e.Type != typ {
		return fmt.Errorf("identity: envelope is %q, want %q", e.Type, typ)
	}
	pub, err := e.Key.Bytes()
	if err != nil {
		return err
	}
	payload, err := base64.StdEncoding.DecodeString(e.Payload)
	if err != nil {
		return fmt.Errorf("identity: bad payload encoding")
	}
	sig, err := base64.StdEncoding.DecodeString(e.Sig)
	if err != nil || !ed25519.Verify(pub, signingInput(typ, payload), sig) {
		return ErrSignature
	}
	return json.Unmarshal(payload, v)
}
