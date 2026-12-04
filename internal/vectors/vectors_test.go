// Package vectors checks the language-independent test vectors in
// testdata/vectors against this implementation.
//
// The vectors are made once from fixed seeds and fixed times and committed.
// This test makes them again and requires byte-equal files (so a change in
// how this implementation signs or encodes shows up as a diff), and it checks
// every signature with plain Ed25519 as another implementation would.
//
// Regenerate after a deliberate protocol change with:
//
//	go test ./internal/vectors -update
package vectors

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"

	"imece/internal/blob"
	"imece/internal/identity"
	"imece/internal/p2p"
	"imece/internal/proto"
)

var update = flag.Bool("update", false, "rewrite testdata/vectors from this implementation")

const (
	dir       = "../../testdata/vectors"
	schemaDir = "../../schema"
	t0        = 1_800_000_000 // every vector's clock
)

// seed is the SHA-256 of a label, so anyone can rebuild the keys.
func seed(label string) []byte {
	s := sha256.Sum256([]byte("imece test vector " + label))
	return s[:]
}

type keyVec struct {
	Name      string             `json:"name"`
	SeedLabel string             `json:"seed_label"`
	Seed      string             `json:"seed"` // base64
	PublicKey identity.PublicKey `json:"public_key"`
}

type envVec struct {
	Name         string            `json:"name"`
	Signer       string            `json:"signer"` // a key's name; "" for a vector whose signer does not matter
	Envelope     identity.Envelope `json:"envelope"`
	SigningInput string            `json:"signing_input,omitempty"` // base64 of the signed bytes, for valid vectors
	Valid        bool              `json:"valid"`
	Why          string            `json:"why,omitempty"`
}

type receiptVec struct {
	Name    string            `json:"name"`
	Receipt identity.Envelope `json:"receipt"`
	Valid   bool              `json:"valid"`
	Why     string            `json:"why,omitempty"`
}

type nameVec struct {
	Name  string `json:"name"`
	Valid bool   `json:"valid"`
}

// networkVec pins v2's secret, its derived keys and one handshake.
type networkVec struct {
	SecretLabel string `json:"secret_label"` // secret = SHA-256("imece test vector " + label)
	Secret      string `json:"secret"`       // its text form
	NetworkID   string `json:"network_id"`
	Rendezvous  string `json:"rendezvous"`
	AuthKey     string `json:"auth_key"` // hex
	LANName     string `json:"lan_name"`
	Handshake   struct {
		Initiator      string `json:"initiator"`       // peer ID of the "owner" key
		Responder      string `json:"responder"`       // peer ID of the "worker" key
		InitiatorNonce string `json:"initiator_nonce"` // hex
		ResponderNonce string `json:"responder_nonce"` // hex
		InitiatorProof string `json:"initiator_proof"` // hex
		ResponderProof string `json:"responder_proof"` // hex
	} `json:"handshake"`
}

type files struct {
	Keys      []keyVec     `json:"keys"`
	Envelopes []envVec     `json:"envelopes"`
	Receipts  []receiptVec `json:"receipts"`
	Names     []nameVec    `json:"names"`
	Network   *networkVec  `json:"network,omitempty"`
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func signingInput(typ string, payload []byte) []byte {
	return append([]byte("imece/v1\n"+typ+"\n"), payload...)
}

// build makes every vector from fixed seeds and times.
func build() files {
	var f files
	keys := map[string]*identity.Key{}
	for _, name := range []string{"owner", "worker", "stranger"} {
		k := must(identity.FromSeed(seed(name)))
		keys[name] = k
		f.Keys = append(f.Keys, keyVec{Name: name, SeedLabel: "imece test vector " + name,
			Seed: base64.StdEncoding.EncodeToString(seed(name)), PublicKey: k.Public()})
	}
	owner, worker, stranger := keys["owner"], keys["worker"], keys["stranger"]
	task := proto.TaskSpec{ID: "t1", Title: "sum of 1 to 10", Body: "Write the answer into answer.md.", Tags: []string{"math"},
		Inputs: []proto.BlobRef{{Name: "notes/hint.txt", SHA256: hexSHA("think of Gauss\n"), Size: 15}}, Size: 1}
	grant := must(owner.Seal(proto.TypeGrant, proto.Grant{V: 1, Task: task, Attempt: 1, OwnerKey: owner.Public(),
		WorkerKey: worker.Public(), ClaimedAt: t0, LeaseUntil: t0 + 45*60}))
	sub := proto.Submission{V: 1, TaskID: "t1", Attempt: 1, OwnerKey: owner.Public(), WorkerKey: worker.Public(),
		Summary: "The sum is 55.", Outputs: []proto.BlobRef{{Name: "answer.md", SHA256: hexSHA("55\n"), Size: 3}},
		ClaimedAt: t0, SubmittedAt: t0 + 600, Effort: proto.Effort{Seconds: 600, Tokens: 1200}}
	subEnv := must(worker.Seal(proto.TypeSubmission, sub))
	receipt := must(owner.Seal(proto.TypeReceipt, proto.Receipt{V: 1, Submission: subEnv, AcceptedAt: t0 + 900, Size: 1}))

	valid := func(name, signer string, env identity.Envelope) {
		payload := must(base64.StdEncoding.DecodeString(env.Payload))
		f.Envelopes = append(f.Envelopes, envVec{Name: name, Signer: signer, Envelope: env, Valid: true,
			SigningInput: base64.StdEncoding.EncodeToString(signingInput(env.Type, payload))})
	}
	valid("grant", "owner", grant)
	valid("submission", "worker", subEnv)
	valid("receipt", "owner", receipt)

	tampered := grant
	tampered.Payload = base64.StdEncoding.EncodeToString(bytes.Replace(must(base64.StdEncoding.DecodeString(grant.Payload)), []byte(`"attempt":1`), []byte(`"attempt":2`), 1))
	relabelled := subEnv
	relabelled.Type = proto.TypeGrant
	rekeyed := grant
	rekeyed.Key = stranger.Public()
	reencoded := grant // the same JSON with a space added: the signature covers bytes, not meaning
	reencoded.Payload = base64.StdEncoding.EncodeToString(append([]byte(" "), must(base64.StdEncoding.DecodeString(grant.Payload))...))
	for _, v := range []envVec{
		{Name: "grant with a changed payload", Envelope: tampered, Why: "the signature does not cover these bytes"},
		{Name: "submission relabelled as a grant", Envelope: relabelled, Why: "the type is part of the signed bytes"},
		{Name: "grant that names another signer", Envelope: rekeyed, Why: "the signature is not by the envelope's key"},
		{Name: "grant re-serialised", Envelope: reencoded, Why: "a verifier checks the bytes as sent, never re-serialised JSON"},
	} {
		f.Envelopes = append(f.Envelopes, v)
	}

	strangerReceipt := must(stranger.Seal(proto.TypeReceipt, proto.Receipt{V: 1, Submission: subEnv, AcceptedAt: t0 + 900}))
	forgedSub := must(stranger.Seal(proto.TypeSubmission, sub)) // names the worker, signed by someone else
	forged := must(owner.Seal(proto.TypeReceipt, proto.Receipt{V: 1, Submission: forgedSub, AcceptedAt: t0 + 900}))
	f.Receipts = []receiptVec{
		{Name: "valid", Receipt: receipt, Valid: true},
		{Name: "signed by someone other than the owner", Receipt: strangerReceipt, Why: "the receipt's key is not the submission's owner_key"},
		{Name: "submission not signed by its worker", Receipt: forged, Why: "the submission's key is not its worker_key"},
	}

	for _, n := range []string{"answer.md", "docs/a b/c.txt", "ünicode/dosya.md", "repo.bundle", ".hidden", "a..b"} {
		f.Names = append(f.Names, nameVec{Name: n, Valid: true})
	}
	for _, n := range []string{"", "/abs", "a//b", "./a", "a/../b", "..", "dot.", "space ", `back\slash`, "c:x", "what?",
		"CON", "con.txt", "sub/LPT9.md", "nul", "tab\there", strings.Repeat("x", 101), strings.Repeat("a/", 120) + "a"} {
		f.Names = append(f.Names, nameVec{Name: n, Valid: false})
	}
	f.Network = buildNetwork(keys["owner"], keys["worker"])
	return f
}

func buildNetwork(initiator, responder *identity.Key) *networkVec {
	var s p2p.Secret
	copy(s[:], seed("network secret"))
	v := &networkVec{SecretLabel: "network secret", Secret: s.String(), NetworkID: s.NetworkID(), Rendezvous: s.Rendezvous(),
		AuthKey: hex.EncodeToString(s.Derive(p2p.LabelAuth)), LANName: s.LANName()}
	ip, rp := must(p2p.PeerOf(initiator.Public())), must(p2p.PeerOf(responder.Public()))
	ni, nr := seed("initiator nonce"), seed("responder nonce")
	key := s.Derive(p2p.LabelAuth)
	v.Handshake.Initiator, v.Handshake.Responder = ip.String(), rp.String()
	v.Handshake.InitiatorNonce, v.Handshake.ResponderNonce = hex.EncodeToString(ni), hex.EncodeToString(nr)
	v.Handshake.InitiatorProof = hex.EncodeToString(p2p.Proof(key, p2p.RoleInitiator, ip, rp, ni, nr))
	v.Handshake.ResponderProof = hex.EncodeToString(p2p.Proof(key, p2p.RoleResponder, ip, rp, ni, nr))
	return v
}

func hexSHA(s string) string {
	sum := sha256.Sum256([]byte(s))
	const hexdigits = "0123456789abcdef"
	out := make([]byte, 0, 64)
	for _, b := range sum {
		out = append(out, hexdigits[b>>4], hexdigits[b&15])
	}
	return string(out)
}

// The vector files, one per part of the protocol.
func parts(f files) map[string]any {
	return map[string]any{
		"keys.json":      map[string]any{"about": "Ed25519 keys made from seed = SHA-256(seed_label). public_key is base64url without padding.", "keys": f.Keys},
		"envelopes.json": map[string]any{"about": "Signed envelopes. A valid one verifies with Ed25519 over signing_input = \"imece/v1\\n\" + type + \"\\n\" + base64-decoded payload.", "envelopes": f.Envelopes},
		"receipts.json":  map[string]any{"about": "Receipts: the owner's envelope wrapping the worker's submission envelope; both signatures and both keys must match.", "receipts": f.Receipts},
		"names.json":     map[string]any{"about": "File names in inputs and outputs (docs/protocol.md, Blob transfer, Names).", "names": f.Names},
		"network.json": map[string]any{"about": "v2: a network secret, the keys HKDF-SHA256 derives from it (info = label, no salt), " +
			"and one /imece/auth/1 handshake. A proof is HMAC-SHA256(auth key) over protocol ID, role, initiator ID, responder ID, " +
			"initiator nonce, responder nonce, each preceded by its length as a big-endian uint16; peer IDs as raw multihash bytes.",
			"network": f.Network},
	}
}

func encode(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func TestVectorFilesAreWhatThisImplementationMakes(t *testing.T) {
	for name, v := range parts(build()) {
		path := filepath.Join(dir, name)
		want := encode(v)
		if *update {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, want, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v (run with -update to make the vectors)", err)
		}
		if !bytes.Equal(bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n")), want) {
			t.Errorf("%s differs from what this implementation makes now", name)
		}
	}
}

// load reads the committed files, as another implementation would.
func load(t *testing.T) files {
	t.Helper()
	var f files
	for name, dst := range map[string]any{
		"keys.json": &struct{ Keys *[]keyVec }{&f.Keys}, "envelopes.json": &struct{ Envelopes *[]envVec }{&f.Envelopes},
		"receipts.json": &struct{ Receipts *[]receiptVec }{&f.Receipts}, "names.json": &struct{ Names *[]nameVec }{&f.Names},
		"network.json": &struct{ Network **networkVec }{&f.Network},
	} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	return f
}

func TestKeysComeFromTheirSeeds(t *testing.T) {
	for _, k := range load(t).Keys {
		s := sha256.Sum256([]byte(k.SeedLabel))
		if base64.StdEncoding.EncodeToString(s[:]) != k.Seed {
			t.Errorf("%s: seed is not SHA-256 of its label", k.Name)
		}
		pub := ed25519.NewKeyFromSeed(s[:]).Public().(ed25519.PublicKey)
		if base64.RawURLEncoding.EncodeToString(pub) != string(k.PublicKey) {
			t.Errorf("%s: public key", k.Name)
		}
	}
}

func TestEnvelopesVerifyWithPlainEd25519(t *testing.T) {
	f := load(t)
	seeds := map[string][]byte{}
	for _, k := range f.Keys {
		seeds[k.Name] = must(base64.StdEncoding.DecodeString(k.Seed))
	}
	for _, v := range f.Envelopes {
		e := v.Envelope
		pub, err := e.Key.Bytes()
		ok := err == nil
		var payload, sig []byte
		if ok {
			payload, err = base64.StdEncoding.DecodeString(e.Payload)
			ok = err == nil
		}
		if ok {
			sig, err = base64.StdEncoding.DecodeString(e.Sig)
			ok = err == nil && ed25519.Verify(pub, signingInput(e.Type, payload), sig)
		}
		if ok != v.Valid {
			t.Errorf("%s: plain Ed25519 says %v, the vector says %v", v.Name, ok, v.Valid)
		}
		var any map[string]any
		if err := e.Open(e.Type, &any); (err == nil) != v.Valid {
			t.Errorf("%s: identity.Open: %v, the vector says valid=%v", v.Name, err, v.Valid)
		}
		if !v.Valid {
			continue
		}
		if v.SigningInput != base64.StdEncoding.EncodeToString(signingInput(e.Type, payload)) {
			t.Errorf("%s: signing_input", v.Name)
		}
		// Ed25519 is deterministic: sealing the same bytes again gives the same envelope.
		k := must(identity.FromSeed(seeds[v.Signer]))
		again, err := k.Seal(e.Type, json.RawMessage(payload))
		if err != nil || again != e {
			t.Errorf("%s: sealing the payload again gives another envelope: %v", v.Name, err)
		}
	}
}

func TestReceipts(t *testing.T) {
	for _, v := range load(t).Receipts {
		_, _, err := proto.OpenReceipt(v.Receipt)
		if (err == nil) != v.Valid {
			t.Errorf("%s: %v, the vector says valid=%v", v.Name, err, v.Valid)
		}
	}
}

func TestNames(t *testing.T) {
	for _, v := range load(t).Names {
		if err := blob.ValidName(v.Name); (err == nil) != v.Valid {
			t.Errorf("%q: %v, the vector says valid=%v", v.Name, err, v.Valid)
		}
	}
}

// schema is the part of a JSON Schema this test reads.
type schema struct {
	Required   []string                   `json:"required"`
	Properties map[string]json.RawMessage `json:"properties"`
	Defs       map[string]schema          `json:"$defs"`
}

func readSchema(t *testing.T, name string) schema {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(schemaDir, name))
	if err != nil {
		t.Fatal(err)
	}
	var s schema
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return s
}

// fits checks that obj has every required field and no field the schema does
// not describe (the protocol lets readers ignore unknown fields, but this
// implementation should send none).
func fits(t *testing.T, what string, s schema, obj map[string]any) {
	t.Helper()
	for _, r := range s.Required {
		if _, ok := obj[r]; !ok {
			t.Errorf("%s: required field %q missing", what, r)
		}
	}
	for k := range obj {
		if _, ok := s.Properties[k]; !ok {
			t.Errorf("%s: field %q is not in the schema", what, k)
		}
	}
}

func TestVectorsFitTheSchemas(t *testing.T) {
	f := load(t)
	env := readSchema(t, "envelope.json")
	common := readSchema(t, "common.json")
	for _, v := range f.Envelopes {
		var e map[string]any
		_ = json.Unmarshal(encode(v.Envelope), &e)
		fits(t, v.Name+" (envelope)", env, e)
		if !v.Valid {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(must(base64.StdEncoding.DecodeString(v.Envelope.Payload)), &payload); err != nil {
			t.Fatal(err)
		}
		fits(t, v.Name, readSchema(t, v.Envelope.Type+".json"), payload)
		if task, ok := payload["task"].(map[string]any); ok {
			fits(t, v.Name+" task", common.Defs["task"], task)
		}
	}
}

// Every peer API body this implementation sends, with each field set, fits
// its definition in peer-api.json.
func TestPeerAPIBodiesFitTheSchema(t *testing.T) {
	api := readSchema(t, "peer-api.json")
	env := identity.Envelope{Type: "grant", Payload: "e30=", Key: "k", Sig: "s"}
	for name, body := range map[string]any{
		"error": proto.ErrorResponse{Error: "x"},
		"member_list": proto.MemberList{Name: "n", Addrs: []string{"/ip4/203.0.113.7/udp/9715/quic-v1"},
			Members: []proto.MemberHint{{NodeKey: "k", Addrs: []string{"/ip4/203.0.113.8/tcp/9715"}}}},
		"member_hint":     proto.MemberHint{NodeKey: "k", Addrs: []string{"a"}},
		"claim_request":   proto.ClaimRequest{Tags: []string{"a"}, WaitSeconds: 5},
		"claim_response":  proto.ClaimResponse{Grant: &env},
		"task_ref":        proto.TaskRef{TaskID: "t", Attempt: 1, Note: "n", Question: "q"},
		"lease_response":  proto.LeaseResponse{LeaseUntil: 1},
		"submit_request":  proto.SubmitRequest{Envelope: env},
		"result_response": proto.ResultResponse{Status: "accepted", Receipt: &env, Feedback: "f"},
		"result_push":     proto.ResultPush{TaskID: "t", Attempt: 1, ResultResponse: proto.ResultResponse{Status: "accepted", Receipt: &env, Feedback: "f"}},
	} {
		def, ok := api.Defs[name]
		if !ok {
			t.Errorf("peer-api.json has no definition %q", name)
			continue
		}
		var obj map[string]any
		_ = json.Unmarshal(encode(body), &obj)
		fits(t, name, def, obj)
	}
}

func TestNetworkSecretAndHandshake(t *testing.T) {
	v := load(t).Network
	s, err := p2p.ParseSecret(v.Secret)
	if err != nil {
		t.Fatal(err)
	}
	label := sha256.Sum256([]byte("imece test vector " + v.SecretLabel))
	if !bytes.Equal(s[:], label[:]) {
		t.Fatal("the secret is not SHA-256 of its label")
	}
	if s.NetworkID() != v.NetworkID || s.Rendezvous() != v.Rendezvous || s.LANName() != v.LANName ||
		hex.EncodeToString(s.Derive(p2p.LabelAuth)) != v.AuthKey {
		t.Fatal("derived keys differ")
	}
	hs := v.Handshake
	ip, err1 := peer.Decode(hs.Initiator)
	rp, err2 := peer.Decode(hs.Responder)
	ni, _ := hex.DecodeString(hs.InitiatorNonce)
	nr, _ := hex.DecodeString(hs.ResponderNonce)
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	// Recomputed by hand, as another implementation would.
	proof := func(role string) string {
		m := hmac.New(sha256.New, s.Derive(p2p.LabelAuth))
		for _, f := range [][]byte{[]byte("/imece/auth/1"), []byte(role), []byte(ip), []byte(rp), ni, nr} {
			m.Write([]byte{byte(len(f) >> 8), byte(len(f))})
			m.Write(f)
		}
		return hex.EncodeToString(m.Sum(nil))
	}
	if proof("initiator") != hs.InitiatorProof || proof("responder") != hs.ResponderProof {
		t.Fatal("proofs differ from the layout")
	}
}
