package proxy

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/user/pggate/internal/pool"
	"github.com/user/pggate/internal/router"
)

// recordedMsg is a frontend message observed by a fake backend.
type recordedMsg struct {
	typ byte
	sql string // for Query ('Q') and Parse ('P') messages
}

// fakeBackend is a minimal PostgreSQL wire-protocol server used to observe
// which backend the proxy routes each message to. Startup packets are
// auto-detected per frame: they are length-prefixed (first byte 0x00 for any
// sane length) while typed frontend messages always start with an ASCII type
// byte. This mirrors how the proxy uses pool connections: only the session
// init connection receives a startup packet; pre-warmed pool connections get
// straight to work.
type fakeBackend struct {
	ln net.Listener

	mu   sync.Mutex
	msgs []recordedMsg
}

func startFakeBackend(t *testing.T) *fakeBackend {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fb := &fakeBackend{ln: ln}
	go fb.acceptLoop()
	t.Cleanup(func() { ln.Close() })
	return fb
}

func (fb *fakeBackend) addr() string { return fb.ln.Addr().String() }

func (fb *fakeBackend) acceptLoop() {
	for {
		conn, err := fb.ln.Accept()
		if err != nil {
			return
		}
		go fb.serve(conn)
	}
}

func writeFrame(w io.Writer, typ byte, body []byte) error {
	msg := make([]byte, 5+len(body))
	msg[0] = typ
	binary.BigEndian.PutUint32(msg[1:5], uint32(4+len(body)))
	copy(msg[5:], body)
	_, err := w.Write(msg)
	return err
}

func (fb *fakeBackend) record(typ byte, sql string) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.msgs = append(fb.msgs, recordedMsg{typ: typ, sql: sql})
}

func (fb *fakeBackend) snapshot() []recordedMsg {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	out := make([]recordedMsg, len(fb.msgs))
	copy(out, fb.msgs)
	return out
}

// sqls returns the SQL of all recorded messages of the given type, in order.
func (fb *fakeBackend) sqls(typ byte) []string {
	var out []string
	for _, m := range fb.snapshot() {
		if m.typ == typ {
			out = append(out, m.sql)
		}
	}
	return out
}

// types returns the sequence of recorded message types as a string.
func (fb *fakeBackend) types() string {
	var b []byte
	for _, m := range fb.snapshot() {
		b = append(b, m.typ)
	}
	return string(b)
}

// parseSQL extracts the query string from a Parse message body
// (statement name cstring, then query cstring).
func parseSQL(body []byte) string {
	i := 0
	for i < len(body) && body[i] != 0 {
		i++
	}
	i++
	j := i
	for j < len(body) && body[j] != 0 {
		j++
	}
	return string(body[i:j])
}

func (fb *fakeBackend) serve(conn net.Conn) {
	defer conn.Close()

	hdr := make([]byte, 5)
	for {
		if _, err := io.ReadFull(conn, hdr[:1]); err != nil {
			return
		}

		// Startup packets have no type byte: they begin with a 4-byte
		// big-endian length, whose first byte is 0x00 for any sane size.
		if hdr[0] == 0 {
			if _, err := io.ReadFull(conn, hdr[1:4]); err != nil {
				return
			}
			n := binary.BigEndian.Uint32(hdr[:4])
			if n < 8 || n > 1<<20 {
				return
			}
			if _, err := io.ReadFull(conn, make([]byte, n-4)); err != nil {
				return
			}
			// AuthenticationOk + ReadyForQuery
			if writeFrame(conn, 'R', []byte{0, 0, 0, 0}) != nil {
				return
			}
			if writeFrame(conn, 'Z', []byte{'I'}) != nil {
				return
			}
			continue
		}

		typ := hdr[0]
		if _, err := io.ReadFull(conn, hdr[1:5]); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(hdr[1:5])
		if n < 4 || n > 1<<24 {
			return
		}
		body := make([]byte, n-4)
		if len(body) > 0 {
			if _, err := io.ReadFull(conn, body); err != nil {
				return
			}
		}

		switch typ {
		case 'Q':
			fb.record('Q', strings.TrimSuffix(string(body), "\x00"))
			if writeFrame(conn, 'C', []byte("SELECT 1\x00")) != nil {
				return
			}
			if writeFrame(conn, 'Z', []byte{'I'}) != nil {
				return
			}
		case 'P':
			fb.record('P', parseSQL(body))
			if writeFrame(conn, '1', nil) != nil { // ParseComplete
				return
			}
		case 'B':
			fb.record('B', "")
			if writeFrame(conn, '2', nil) != nil { // BindComplete
				return
			}
		case 'E':
			fb.record('E', "")
			if writeFrame(conn, 'C', []byte("SELECT 1\x00")) != nil {
				return
			}
		case 'D': // Describe
			if writeFrame(conn, 'n', nil) != nil { // NoData
				return
			}
		case 'C': // Close
			if writeFrame(conn, '3', nil) != nil { // CloseComplete
				return
			}
		case 'S': // Sync
			fb.record('S', "")
			if writeFrame(conn, 'Z', []byte{'I'}) != nil {
				return
			}
		case 'H': // Flush — no response
		case 'X': // Terminate
			return
		default:
			return
		}
	}
}

// testClient is the client end of a net.Pipe connected to the proxy.
type testClient struct {
	t    *testing.T
	conn net.Conn
}

func newTestClient(t *testing.T, p *Proxy) *testClient {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	go p.HandleClient(context.Background(), serverConn)
	t.Cleanup(func() { clientConn.Close() })
	c := &testClient{t: t, conn: clientConn}
	c.startup()
	return c
}

func (c *testClient) startup() {
	c.t.Helper()
	body := []byte{0, 3, 0, 0} // protocol 3.0
	body = append(body, []byte("user\x00pggate\x00\x00")...)
	msg := make([]byte, 4+len(body))
	binary.BigEndian.PutUint32(msg[:4], uint32(len(msg)))
	copy(msg[4:], body)
	if _, err := c.conn.Write(msg); err != nil {
		c.t.Fatalf("startup write: %v", err)
	}
	c.readUntilReady()
}

func (c *testClient) readUntilReady() {
	c.t.Helper()
	hdr := make([]byte, 5)
	for {
		if _, err := io.ReadFull(c.conn, hdr[:1]); err != nil {
			c.t.Fatalf("read type: %v", err)
		}
		typ := hdr[0]
		if _, err := io.ReadFull(c.conn, hdr[1:5]); err != nil {
			c.t.Fatalf("read length: %v", err)
		}
		n := binary.BigEndian.Uint32(hdr[1:5])
		if n < 4 || n > 1<<24 {
			c.t.Fatalf("invalid response length %d", n)
		}
		if _, err := io.ReadFull(c.conn, make([]byte, n-4)); err != nil {
			c.t.Fatalf("read body: %v", err)
		}
		if typ == 'Z' {
			return
		}
	}
}

// query runs a simple-protocol query and reads until ReadyForQuery.
func (c *testClient) query(sql string) {
	c.t.Helper()
	if err := writeFrame(c.conn, 'Q', append([]byte(sql), 0)); err != nil {
		c.t.Fatalf("query write: %v", err)
	}
	c.readUntilReady()
}

// extended runs one extended-protocol cycle (Parse/Bind/Execute/Sync).
func (c *testClient) extended(sql string) {
	c.t.Helper()
	// Parse: unnamed statement + query + 0 param types
	pbody := []byte{0}
	pbody = append(pbody, []byte(sql)...)
	pbody = append(pbody, 0, 0, 0)
	if err := writeFrame(c.conn, 'P', pbody); err != nil {
		c.t.Fatalf("parse write: %v", err)
	}
	// Bind: unnamed portal + unnamed stmt + 0 formats + 0 params + 0 result formats
	if err := writeFrame(c.conn, 'B', []byte{0, 0, 0, 0, 0, 0, 0, 0}); err != nil {
		c.t.Fatalf("bind write: %v", err)
	}
	// Execute: unnamed portal + no row limit
	if err := writeFrame(c.conn, 'E', []byte{0, 0, 0, 0, 0}); err != nil {
		c.t.Fatalf("execute write: %v", err)
	}
	if err := writeFrame(c.conn, 'S', nil); err != nil {
		c.t.Fatalf("sync write: %v", err)
	}
	c.readUntilReady()
}

func setupProxyEnv(t *testing.T) (*Proxy, *pool.PoolManager, *fakeBackend, *fakeBackend) {
	t.Helper()
	primary := startFakeBackend(t)
	replica := startFakeBackend(t)

	pm := pool.NewPoolManager(pool.PoolManagerConfig{
		PrimaryAddr:     primary.addr(),
		ReplicaAddrs:    []string{replica.addr()},
		PrimarySize:     4,
		ReplicaSize:     4,
		IdleTimeout:     time.Minute,
		CleanupInterval: 30 * time.Second,
	})
	t.Cleanup(pm.Close)

	p := NewProxy(ProxyConfig{
		PoolManager: pm,
		Router:      router.NewRouter(),
	})
	return p, pm, primary, replica
}

// Simple protocol: SET pins the session to the primary until RESET ALL;
// BEGIN pins it until COMMIT. Only then may reads return to the replica.
func TestSessionSimpleQueryStateRouting(t *testing.T) {
	p, _, primary, replica := setupProxyEnv(t)
	c := newTestClient(t, p)

	c.query("SELECT 1")                    // → replica
	c.query("SET application_name TO 'x'") // → primary, pins session
	c.query("SELECT 2")                    // → primary (session variables set)
	c.query("RESET ALL")                   // → primary, clears session variables
	c.query("SELECT 3")                    // → replica again
	c.query("BEGIN")                       // → primary, starts transaction
	c.query("SELECT 4")                    // → primary (in transaction)
	c.query("COMMIT")                      // → primary, ends transaction
	c.query("SELECT 5")                    // → replica again

	wantReplica := []string{"SELECT 1", "SELECT 3", "SELECT 5"}
	if got := replica.sqls('Q'); !reflect.DeepEqual(got, wantReplica) {
		t.Errorf("replica queries = %v, want %v", got, wantReplica)
	}

	wantPrimary := []string{
		"SET application_name TO 'x'",
		"SELECT 2",
		"RESET ALL",
		"BEGIN",
		"SELECT 4",
		"COMMIT",
	}
	if got := primary.sqls('Q'); !reflect.DeepEqual(got, wantPrimary) {
		t.Errorf("primary queries = %v, want %v", got, wantPrimary)
	}
}

// Extended protocol: the same state machine applies, and Bind/Execute/Sync
// always follow the backend chosen at Parse time.
func TestSessionExtendedProtocolStateRouting(t *testing.T) {
	p, _, primary, replica := setupProxyEnv(t)
	c := newTestClient(t, p)

	c.extended("SELECT 1")   // → replica
	c.extended("SET a TO 1") // → primary, pins session
	c.extended("SELECT 2")   // → primary (pinned)
	c.extended("RESET ALL")  // → primary, clears session variables
	c.extended("SELECT 3")   // → replica again
	c.extended("BEGIN")      // → primary, starts transaction
	c.extended("SELECT 4")   // → primary (in transaction)
	c.extended("COMMIT")     // → primary, ends transaction
	c.extended("SELECT 5")   // → replica again

	wantReplica := []string{"SELECT 1", "SELECT 3", "SELECT 5"}
	if got := replica.sqls('P'); !reflect.DeepEqual(got, wantReplica) {
		t.Errorf("replica parses = %v, want %v", got, wantReplica)
	}

	wantPrimary := []string{"SET a TO 1", "SELECT 2", "RESET ALL", "BEGIN", "SELECT 4", "COMMIT"}
	if got := primary.sqls('P'); !reflect.DeepEqual(got, wantPrimary) {
		t.Errorf("primary parses = %v, want %v", got, wantPrimary)
	}

	// Every extended cycle must deliver Parse, Bind, Execute and Sync to the
	// same backend — the target must not change between Parse and Sync.
	if got, want := replica.types(), "PBESPBESPBES"; got != want {
		t.Errorf("replica message sequence = %q, want %q", got, want)
	}
	if got, want := primary.types(), "PBESPBESPBESPBESPBESPBES"; got != want {
		t.Errorf("primary message sequence = %q, want %q", got, want)
	}
}

// A session pinned by a simple-protocol SET must also route subsequent
// extended-protocol statements to the primary (state is shared across
// protocols), and RESET ALL via the extended protocol must unpin it.
func TestSessionCrossProtocolPinning(t *testing.T) {
	p, _, primary, replica := setupProxyEnv(t)
	c := newTestClient(t, p)

	c.query("SET search_path TO myschema") // simple protocol pins the session
	c.extended("SELECT 1")                 // extended protocol must go to primary
	c.extended("RESET ALL")                // extended protocol clears the pin
	c.query("SELECT 2")                    // simple protocol back to replica

	if got, want := replica.sqls('Q'), []string{"SELECT 2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("replica queries = %v, want %v", got, want)
	}
	if got, want := primary.sqls('P'), []string{"SELECT 1", "RESET ALL"}; !reflect.DeepEqual(got, want) {
		t.Errorf("primary parses = %v, want %v", got, want)
	}
	if got := replica.sqls('P'); len(got) != 0 {
		t.Errorf("replica should see no Parse messages, got %v", got)
	}
}

// After a reload swaps the replica set, an existing session's next read must
// use the new replica, and returning its old connection must not fail.
func TestSessionContinuesAcrossReplicaReload(t *testing.T) {
	p, pm, _, replica1 := setupProxyEnv(t)
	replica2 := startFakeBackend(t)
	c := newTestClient(t, p)

	c.query("SELECT 1") // → replica1

	if err := pm.ReloadReplicas([]string{replica2.addr()}, 4, time.Minute, 30*time.Second, nil); err != nil {
		t.Fatalf("ReloadReplicas() error: %v", err)
	}

	c.query("SELECT 2") // → replica2 (new set), session survives the reload

	if got, want := replica1.sqls('Q'), []string{"SELECT 1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("replica1 queries = %v, want %v", got, want)
	}
	if got, want := replica2.sqls('Q'), []string{"SELECT 2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("replica2 queries = %v, want %v", got, want)
	}
}
