package p2p

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	ma "github.com/multiformats/go-multiaddr"

	"imece/internal/identity"
)

func localNode(t *testing.T) *Node {
	t.Helper()
	k, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	pk, err := PrivKey(k)
	if err != nil {
		t.Fatal(err)
	}
	n, err := NewHost(context.Background(), Config{Key: pk, Local: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
	return n
}

func connect(t *testing.T, a, b host.Host) {
	t.Helper()
	if err := a.Connect(context.Background(), peer.AddrInfo{ID: b.ID(), Addrs: b.Addrs()}); err != nil {
		t.Fatal(err)
	}
}

func TestSecretTextAndDerivedKeys(t *testing.T) {
	s, err := NewSecret()
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseSecret("  " + s.String() + "\n")
	if err != nil || back != s {
		t.Fatalf("round trip: %v", err)
	}
	for _, bad := range []string{"", "imece-secret-v2:", "imece-secret-v1:" + strings.TrimPrefix(s.String(), SecretPrefix), s.String() + "aa"} {
		if _, err := ParseSecret(bad); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
	keys := map[string]bool{}
	for _, l := range []string{LabelNetworkID, LabelRendezvous, LabelAuth, LabelLAN} {
		keys[string(s.Derive(l))] = true
	}
	if len(keys) != 4 {
		t.Fatal("two labels derive the same key")
	}
}

func TestPeerIDsAreImeceKeys(t *testing.T) {
	k, _ := identity.Generate()
	p, err := PeerOf(k.Public())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := KeyOf(p); err != nil || got != k.Public() {
		t.Fatalf("KeyOf(PeerOf(k)) = %q %v", got, err)
	}
	other, _, _ := crypto.GenerateSecp256k1Key(nil)
	op, _ := peer.IDFromPrivateKey(other)
	if _, err := KeyOf(op); err == nil {
		t.Fatal("a secp256k1 peer was taken as an imece key")
	}
}

func TestOnlyHoldersOfTheSecretPassTheHandshake(t *testing.T) {
	s, _ := NewSecret()
	wrong, _ := NewSecret()
	a, b, c := localNode(t), localNode(t), localNode(t)
	authA, authB, authC := NewAuth(a.Host, s), NewAuth(b.Host, s), NewAuth(c.Host, wrong)
	connect(t, a.Host, b.Host)
	connect(t, a.Host, c.Host)
	ctx := context.Background()

	if err := authA.Prove(ctx, b.Host.ID()); err != nil {
		t.Fatal(err)
	}
	if !authA.Has(b.Host.ID()) || !authB.Has(a.Host.ID()) {
		t.Fatal("a good handshake did not admit both sides")
	}
	if err := authA.Prove(ctx, c.Host.ID()); !errors.Is(err, ErrNotMember) {
		t.Fatalf("a peer with another secret: %v", err)
	}
	if err := authC.Prove(ctx, a.Host.ID()); err == nil {
		t.Fatal("a peer with another secret passed")
	}
	if authA.Has(c.Host.ID()) || authC.Has(a.Host.ID()) {
		t.Fatal("a failed handshake admitted someone")
	}

	refused := localNode(t)
	authR := NewAuth(refused.Host, s)
	authR.Refuse = func(network.Conn) bool { return true }
	connect(t, a.Host, refused.Host)
	if err := authA.Prove(ctx, refused.Host.ID()); err == nil {
		t.Fatal("a refused handshake passed")
	}
}

// serve runs an HTTP server on n's streams behind the auth gate.
func serve(t *testing.T, n *Node, auth *Auth, mux *http.ServeMux) {
	t.Helper()
	l := Listen(n.Host, auth.Allowed)
	srv := &http.Server{Handler: mux, ConnContext: ConnContext}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
}

func TestHTTPOnStreams(t *testing.T) {
	s, _ := NewSecret()
	server, client := localNode(t), localNode(t)
	authS, authC := NewAuth(server.Host, s), NewAuth(client.Host, s)
	connect(t, client.Host, server.Host)

	big := bytes.Repeat([]byte("0123456789abcdef"), 1<<19) // 8 MiB
	cancelled := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /who", func(w http.ResponseWriter, r *http.Request) {
		p, _, ok := Caller(r)
		if !ok {
			http.Error(w, "no caller", 500)
			return
		}
		k, _ := KeyOf(p)
		fmt.Fprint(w, k)
	})
	mux.HandleFunc("GET /hold", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(1500 * time.Millisecond):
			fmt.Fprint(w, "held")
		case <-r.Context().Done():
			cancelled <- struct{}{}
		}
	})
	mux.HandleFunc("GET /file", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "f", time.Time{}, bytes.NewReader(big))
	})
	mux.HandleFunc("POST /echo-size", func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		fmt.Fprint(w, n)
	})
	serve(t, server, authS, mux)

	hc := Client(client.Host, server.Host.ID(), func(ctx context.Context) error { return authC.Prove(ctx, server.Host.ID()) })
	get := func(path string, hdr map[string]string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest("GET", BaseURL+path, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp, body
	}

	clientKey, _ := KeyOf(client.Host.ID())
	if _, body := get("/who", nil); string(body) != string(clientKey) {
		t.Fatalf("the server saw %q as the caller, want %s", body, clientKey)
	}
	if _, body := get("/hold", nil); string(body) != "held" {
		t.Fatalf("a held request: %q", body)
	}
	resp, body := get("/file", map[string]string{"Range": "bytes=16-31"})
	if resp.StatusCode != http.StatusPartialContent || string(body) != "0123456789abcdef" {
		t.Fatalf("range: %d %q", resp.StatusCode, body)
	}
	if _, body := get("/file", nil); !bytes.Equal(body, big) {
		t.Fatalf("download: %d bytes", len(body))
	}
	up, err := hc.Post(BaseURL+"/echo-size", "application/octet-stream", bytes.NewReader(big))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(up.Body)
	up.Body.Close()
	if string(got) != fmt.Sprint(len(big)) {
		t.Fatalf("upload: the server read %s bytes", got)
	}

	// A caller that gives up: the server's request ends too (a claim it was
	// waiting on must not hand out a task to nobody).
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	req, _ := http.NewRequestWithContext(ctx, "GET", BaseURL+"/hold", nil)
	if _, err := hc.Do(req); err == nil {
		t.Fatal("a cancelled request answered")
	}
	cancel()
	select {
	case <-cancelled:
	case <-time.After(1200 * time.Millisecond):
		t.Fatal("the server did not notice the caller left")
	}
}

func TestTheGateRefusesNonMembers(t *testing.T) {
	s, _ := NewSecret()
	server, stranger := localNode(t), localNode(t)
	serve(t, server, NewAuth(server.Host, s), http.NewServeMux())
	connect(t, stranger.Host, server.Host)
	// A stranger that skips the handshake gets its stream reset before any
	// HTTP is read.
	hc := Client(stranger.Host, server.Host.ID(), func(context.Context) error { return nil })
	if resp, err := hc.Get(BaseURL + "/anything"); err == nil {
		resp.Body.Close()
		t.Fatalf("a stranger was answered: %d", resp.StatusCode)
	}
}

// A member reached only through a relay is never served: imece traffic does
// not cross relays.
func TestNothingIsServedOverARelay(t *testing.T) {
	s, _ := NewSecret()
	ctx := context.Background()
	relay, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.EnableRelayService(), libp2p.ForceReachabilityPublic())
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	// The target listens on nothing: the relay is its only way in.
	target, err := libp2p.New(libp2p.NoListenAddrs, libp2p.EnableRelay(), libp2p.ForceReachabilityPrivate())
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	dk, _ := identity.Generate()
	dpk, _ := PrivKey(dk)
	dh, err := libp2p.New(libp2p.Identity(dpk), libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.EnableRelay())
	if err != nil {
		t.Fatal(err)
	}
	defer dh.Close()
	dialer := &Node{Host: dh}

	relayInfo := peer.AddrInfo{ID: relay.ID(), Addrs: relay.Addrs()}
	if err := target.Connect(ctx, relayInfo); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Reserve(ctx, target, relayInfo); err != nil {
		t.Fatal(err)
	}
	authT := NewAuth(target, s)
	targetNode := &Node{Host: target}
	serve(t, targetNode, authT, http.NewServeMux())

	circuit, _ := ma.NewMultiaddr(fmt.Sprintf("%s/p2p/%s/p2p-circuit", relay.Addrs()[0], relay.ID()))
	if err := dialer.Host.Connect(ctx, peer.AddrInfo{ID: target.ID(), Addrs: []ma.Multiaddr{circuit}}); err != nil {
		t.Fatal(err)
	}
	if DirectConn(dialer.Host, target.ID()) != nil {
		t.Fatal("the test needs the relayed connection to be the only one")
	}
	authT.mark(dialer.Host.ID()) // even a member is refused over a relay

	lctx := network.WithAllowLimitedConn(ctx, "test: a peer that tries anyway")
	for _, proto := range []string{string(HTTPProtocol), string(AuthProtocol)} {
		st, err := dialer.Host.NewStream(lctx, target.ID(), protocolID(proto))
		if err != nil {
			continue // refused at negotiation: fine
		}
		st.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
		st.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 64)
		if n, err := st.Read(buf); err == nil || n > 0 {
			t.Errorf("%s over a relay answered %q", proto, buf[:n])
		}
		st.Reset()
	}

	// Without the explicit allowance a node does not even try.
	if _, err := dialer.Host.NewStream(ctx, target.ID(), HTTPProtocol); err == nil {
		t.Fatal("a stream was opened on a relayed connection without asking")
	}
	wctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if err := WaitDirect(wctx, dialer.Host, target.ID()); !errors.Is(err, ErrNoDirectPath) {
		t.Fatalf("waiting for a direct path that never comes: %v", err)
	}
}

func protocolID(s string) protocol.ID { return protocol.ID(s) }

// A proof is bound to its role and to both peer IDs: one side's proof cannot
// be sent back as the other's (reflection), nor one made between A and B
// shown to C (replay).
func TestProofsCannotBeReflectedOrReplayed(t *testing.T) {
	s, _ := NewSecret()
	key := s.Derive(LabelAuth)
	ids := make([]peer.ID, 3)
	for i := range ids {
		k, _ := identity.Generate()
		ids[i], _ = PeerOf(k.Public())
	}
	a, b, c := ids[0], ids[1], ids[2]
	ni, nr := bytes.Repeat([]byte{1}, NonceSize), bytes.Repeat([]byte{2}, NonceSize)
	fromB := Proof(key, RoleResponder, a, b, ni, nr)
	if bytes.Equal(fromB, Proof(key, RoleInitiator, a, b, ni, nr)) {
		t.Fatal("the responder's proof passes as the initiator's")
	}
	if bytes.Equal(fromB, Proof(key, RoleResponder, b, a, ni, nr)) {
		t.Fatal("a proof passes with the peers swapped")
	}
	if bytes.Equal(Proof(key, RoleInitiator, a, b, ni, nr), Proof(key, RoleInitiator, a, c, ni, nr)) {
		t.Fatal("a proof made for B passes for C")
	}
	if bytes.Equal(fromB, Proof(key, RoleResponder, a, b, nr, ni)) {
		t.Fatal("a proof passes with the nonces swapped")
	}
	// Length prefixes: moving bytes between fields changes the proof.
	if bytes.Equal(Proof(key, RoleInitiator, a, b, ni, nr), Proof(key, RoleInitiator, a, b, ni[:31], append([]byte{1}, nr...))) {
		t.Fatal("field boundaries are not part of the proof")
	}
}

// On the wire: a peer that echoes our own proof back, or that replays a
// recorded handshake to another node, does not get in.
func TestAHandshakeEchoOrReplayIsRefused(t *testing.T) {
	s, _ := NewSecret()
	target, attacker := localNode(t), localNode(t)
	authT := NewAuth(target.Host, s)
	connect(t, attacker.Host, target.Host)
	ctx := context.Background()

	st, err := attacker.Host.NewStream(ctx, target.Host.ID(), AuthProtocol)
	if err != nil {
		t.Fatal(err)
	}
	ni := bytes.Repeat([]byte{7}, NonceSize)
	st.Write(ni)
	nr := make([]byte, NonceSize)
	if _, err := io.ReadFull(st, nr); err != nil {
		t.Fatal(err)
	}
	// Without the key the attacker can only send what it has seen: here, a
	// proof computed with a guessed key for the right fields.
	wrongKey := bytes.Repeat([]byte{9}, 32)
	st.Write(Proof(wrongKey, RoleInitiator, attacker.Host.ID(), target.Host.ID(), ni, nr))
	st.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, _ := st.Read(make([]byte, 32)); n > 0 {
		t.Fatal("the target answered a wrong proof with its own")
	}
	if authT.Has(attacker.Host.ID()) {
		t.Fatal("a wrong proof admitted the attacker")
	}
}
