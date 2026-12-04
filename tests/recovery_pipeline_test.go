// Package test contains end-to-end and integration tests for the
// write -> persistence -> restart recovery chain:
//   - TTL semantics (absolute deadlines) survive restart over both TCP and HTTP;
//   - AOF rewrite concurrent with writes loses nothing and replays to the
//     same key set as the live store;
//   - pre-existing RDB v1 / legacy AOF files still load;
//   - SIGINT-style graceful shutdown refuses new connections while in-flight
//     requests are answered.
package test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hoangNguyenDev3/kache/pubsub"
	"github.com/hoangNguyenDev3/kache/resp"
	"github.com/hoangNguyenDev3/kache/server"
	"github.com/hoangNguyenDev3/kache/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stack handles a real TCP + HTTP stack backed by one store on random ports.
type stack struct {
	s        *store.Store
	tcp      *server.TCPServer
	http     *server.HTTPServer
	tcpAddr  string
	httpBase string
}

func startStack(t *testing.T, dir, aofName, rdbName string, policy store.FsyncPolicy) *stack {
	t.Helper()
	aofPath := filepath.Join(dir, aofName)
	rdbPath := filepath.Join(dir, rdbName)
	s := store.New(&store.StoreConfig{AOFPath: aofPath, RDBPath: rdbPath})
	require.NoError(t, s.EnableAOF(aofPath, policy))

	tcpSrv := server.NewTCPServer(s, &server.Config{ClientTimeout: 30 * time.Second}, pubsub.New())
	tcpLn, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	tcpAddr := tcpLn.Addr().String()
	require.NoError(t, tcpLn.Close())
	require.NoError(t, tcpSrv.Start(tcpAddr))

	httpSrv := server.NewHTTPServer(s, "")
	httpLn, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	httpAddr := httpLn.Addr().String()
	require.NoError(t, httpLn.Close())
	go func() {
		if err := httpSrv.Start(httpAddr); err != nil && err != http.ErrServerClosed {
			t.Errorf("http server error: %v", err)
		}
	}()

	// Wait for the HTTP listener to accept.
	require.Eventually(t, func() bool {
		c, err := net.DialTimeout("tcp", httpAddr, 50*time.Millisecond)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	}, 2*time.Second, 20*time.Millisecond)

	return &stack{s: s, tcp: tcpSrv, http: httpSrv, tcpAddr: tcpAddr, httpBase: "http://" + httpAddr}
}

func (st *stack) shutdown(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, server.GracefulShutdown(ctx, st.tcp, st.http, st.s))
}

// tcpCmd opens a fresh connection, sends cmd and reads one RESP value.
func tcpCmd(t *testing.T, addr string, cmd []string) resp.Value {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write(resp.FormatCommand(cmd))
	require.NoError(t, err)
	v, err := resp.Parse(bufio.NewReader(conn))
	require.NoError(t, err)
	return v
}

// tcpConn is a small helper for multi-response conversations.
type tcpConn struct {
	conn   net.Conn
	reader *bufio.Reader
}

func dialTCP(t *testing.T, addr string) *tcpConn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	return &tcpConn{conn: conn, reader: bufio.NewReader(conn)}
}

func (c *tcpConn) writeRaw(t *testing.T, raw string) {
	t.Helper()
	_, err := c.conn.Write([]byte(raw))
	require.NoError(t, err)
}

func (c *tcpConn) read(t *testing.T) resp.Value {
	t.Helper()
	v, err := resp.Parse(c.reader)
	require.NoError(t, err)
	return v
}

func (c *tcpConn) close() { _ = c.conn.Close() }

func httpJSON(t *testing.T, method, url string, body any) (int, map[string]any) {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, url, rdr)
	require.NoError(t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return resp.StatusCode, out
}

// TestRecoveryPipelineTTLAndRewrite drives the complete required sample:
// TTL writes through both entries, expiry of short-lived keys, an absolute
// deadline key, a transactional TTL write, a rewrite under concurrent writes,
// then a simulated process restart and full verification of keys and TTLs.
func TestRecoveryPipelineTTLAndRewrite(t *testing.T) {
	dir := t.TempDir()

	// ---- Phase 1: write through TCP + HTTP --------------------------------
	st := startStack(t, dir, "appendonly.aof", "dump.rdb", store.FsyncEverySec)
	// Ensure servers and the AOF handle are torn down even if an assertion
	// below calls FailNow before the explicit mid-test shutdown.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = st.tcp.Shutdown(ctx)
		_ = st.http.Shutdown(ctx)
		_ = st.s.ClosePersistence()
	})
	addr := st.tcpAddr
	base := st.httpBase

	// 30s TTL via TCP (relative EX).
	v := tcpCmd(t, addr, []string{"SET", "tcp30", "tcp-val", "EX", "30"})
	assert.Equal(t, byte('+'), v.Type)
	assert.Equal(t, "OK", v.Str)

	// 30s TTL via HTTP envelope with the ttl field.
	code, body := httpJSON(t, http.MethodPost, base+"/v1/kv/http30",
		map[string]any{"value": "http-val", "ttl": 30})
	assert.Equal(t, http.StatusOK, code, body)

	// 30s TTL via HTTP query parameter with a bare JSON-string body.
	req, err := http.NewRequest(http.MethodPost, base+"/v1/kv/httpraw?ttl=30",
		bytes.NewReader([]byte(`"raw-http-val"`)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	hr, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	require.NoError(t, err)
	hr.Body.Close()
	assert.Equal(t, http.StatusOK, hr.StatusCode)

	// Precise absolute-deadline key via TCP PXAT: the post-restart remaining
	// TTL must match this exact deadline (never reset to the original TTL).
	// Use a generous window so race-instrumented/contended runs do not expire
	// it before the restart-phase assertion.
	deadlineMS := time.Now().Add(30 * time.Second).Truncate(time.Millisecond).UnixMilli()
	v = tcpCmd(t, addr, []string{"SET", "keep-abs", "keep-val", "PXAT", fmt.Sprintf("%d", deadlineMS)})
	assert.Equal(t, byte('+'), v.Type)
	assert.Equal(t, "OK", v.Str)

	// Short-lived keys that must be dead before/after restart.
	tcpCmd(t, addr, []string{"SET", "fasttcp", "f", "EX", "1"})
	code, _ = httpJSON(t, http.MethodPost, base+"/v1/kv/fasthttp?ttl=1",
		map[string]any{"value": "fast"})
	assert.Equal(t, http.StatusOK, code)

	// Permanent keys through both entries.
	tcpCmd(t, addr, []string{"SET", "perm", "permval"})
	code, _ = httpJSON(t, http.MethodPost, base+"/v1/kv/httpperm",
		map[string]any{"value": "perm-http"})
	assert.Equal(t, http.StatusOK, code)

	// Transactional SET ... EX through MULTI/EXEC (previously dropped TTL in
	// the AOF via SetUnlocked).
	tx := dialTCP(t, addr)
	tx.writeRaw(t, "*1\r\n$5\r\nMULTI\r\n")
	multiResp := tx.read(t)
	require.Equal(t, resp.Value{Type: resp.SimpleString, Str: "OK"}, multiResp,
		"MULTI response: %+v err=%v", multiResp, multiResp.Err)
	tx.writeRaw(t, "*5\r\n$3\r\nSET\r\n$3\r\ntx1\r\n$3\r\nval\r\n$2\r\nEX\r\n$2\r\n60\r\n")
	queuedResp := tx.read(t)
	require.Equal(t, "QUEUED", queuedResp.Str, "SET queued response: %+v err=%v", queuedResp, queuedResp.Err)
	tx.writeRaw(t, "*1\r\n$4\r\nEXEC\r\n")
	execResp := tx.read(t)
	require.Equal(t, byte(resp.Array), execResp.Type, "EXEC response: %+v err=%v", execResp, execResp.Err)
	require.Len(t, execResp.Array, 1)
	assert.Equal(t, "OK", execResp.Array[0].Str)
	tx.close()

	// Cross-entry TTL visibility before restart.
	pttl := tcpCmd(t, addr, []string{"PTTL", "http30"})
	assert.Greater(t, pttl.Int, int64(25_000), "HTTP-set TTL visible over TCP: %d", pttl.Int)
	code, ttlBody := httpJSON(t, http.MethodGet, base+"/v1/kv/tcp30/ttl", nil)
	assert.Equal(t, http.StatusOK, code)
	assert.Greater(t, ttlBody["ttl_ms"].(float64), float64(25_000))

	// Let the 1s keys expire.
	time.Sleep(1300 * time.Millisecond)
	gv := tcpCmd(t, addr, []string{"GET", "fasttcp"})
	assert.Equal(t, byte('$'), gv.Type)
	assert.Equal(t, "", gv.Str, "expired TCP key must read as empty")
	code, _ = httpJSON(t, http.MethodGet, base+"/v1/kv/fasthttp", nil)
	assert.Equal(t, http.StatusNotFound, code)

	// ---- Rewrite under concurrent writes ----------------------------------
	expectedRW := map[string]string{}
	var rwMu sync.Mutex
	var rwWG sync.WaitGroup

	// Kick off writers first so they overlap the rewrite barrier.
	for g := 0; g < 4; g++ {
		rwWG.Add(1)
		go func(g int) {
			defer rwWG.Done()
			conn, cErr := net.Dial("tcp", addr)
			if cErr != nil {
				return
			}
			defer conn.Close()
			r := bufio.NewReader(conn)
			for i := 0; i < 120; i++ {
				key := fmt.Sprintf("rw-tcp-%d-%d", g, i)
				val := fmt.Sprintf("tv-%d-%d", g, i)
				cmd := resp.FormatCommand([]string{"SET", key, val})
				if _, wErr := conn.Write(cmd); wErr != nil {
					return
				}
				rv, pErr := resp.Parse(r)
				if pErr != nil || rv.Str != "OK" {
					return
				}
				rwMu.Lock()
				expectedRW[key] = val
				rwMu.Unlock()
			}
		}(g)
	}
	httpClient := &http.Client{Timeout: 10 * time.Second}
	for g := 0; g < 2; g++ {
		rwWG.Add(1)
		go func(g int) {
			defer rwWG.Done()
			for i := 0; i < 100; i++ {
				key := fmt.Sprintf("rw-http-%d-%d", g, i)
				val := fmt.Sprintf("hv-%d-%d", g, i)
				b, _ := json.Marshal(map[string]string{"value": val})
				r, rErr := httpClient.Post(base+"/v1/kv/"+key, "application/json", bytes.NewReader(b))
				if rErr != nil {
					return
				}
				r.Body.Close()
				if r.StatusCode != 200 {
					return
				}
				rwMu.Lock()
				expectedRW[key] = val
				rwMu.Unlock()
			}
		}(g)
	}

	time.Sleep(50 * time.Millisecond)
	bg := tcpCmd(t, addr, []string{"BGREWRITEAOF"})
	assert.Contains(t, bg.Str, "started")
	require.True(t, st.s.WaitRewrite(15*time.Second), "AOF rewrite did not finish")
	rwWG.Wait()

	// Sanity: all rewrite-era keys are live in the source store.
	sourceKeys := st.s.Keys("*")
	sourceSet := map[string]bool{}
	for _, k := range sourceKeys {
		sourceSet[k] = true
	}
	for k := range expectedRW {
		assert.True(t, sourceSet[k], "rewrite-era key missing before shutdown: %s", k)
	}

	// ---- Graceful shutdown + final RDB snapshot ----------------------------
	st.shutdown(t)
	require.NoError(t, st.s.SaveRDB(filepath.Join(dir, "dump.rdb")))

	// ---- Simulate process restart: fresh store loading both files ---------
	s2 := store.New(&store.StoreConfig{
		AOFPath: filepath.Join(dir, "appendonly.aof"),
		RDBPath: filepath.Join(dir, "dump.rdb"),
	})
	require.NoError(t, s2.LoadRDB(filepath.Join(dir, "dump.rdb")))
	require.NoError(t, s2.LoadAOF(filepath.Join(dir, "appendonly.aof")))
	require.NoError(t, s2.EnableAOF(filepath.Join(dir, "appendonly.aof"), store.FsyncAlways))

	st2 := startStackWithStore(t, dir, s2)
	addr2 := st2.tcpAddr
	base2 := st2.httpBase
	defer st2.shutdown(t)

	// TCP 30s key: value intact, TTL not pulled back to 30s.
	gv = tcpCmd(t, addr2, []string{"GET", "tcp30"})
	assert.Equal(t, "$", string(gv.Type))
	assert.Equal(t, "tcp-val", gv.Str)
	pttl = tcpCmd(t, addr2, []string{"PTTL", "tcp30"})
	assert.Greater(t, pttl.Int, int64(20_000), "tcp30 remaining TTL too small: %d", pttl.Int)
	assert.LessOrEqual(t, pttl.Int, int64(30_500), "tcp30 TTL was extended: %d", pttl.Int)

	// HTTP-envelope TTL key survives and is visible over HTTP + TCP.
	code, body = httpJSON(t, http.MethodGet, base2+"/v1/kv/http30", nil)
	assert.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "http-val", body["value"])
	code, ttlBody = httpJSON(t, http.MethodGet, base2+"/v1/kv/http30/ttl", nil)
	assert.Equal(t, http.StatusOK, code)
	assert.Greater(t, ttlBody["ttl_ms"].(float64), float64(20_000))
	pttl = tcpCmd(t, addr2, []string{"PTTL", "http30"})
	assert.Greater(t, pttl.Int, int64(20_000), "HTTP TTL not shared via TCP after restart: %d", pttl.Int)

	// Bare-string HTTP key.
	code, body = httpJSON(t, http.MethodGet, base2+"/v1/kv/httpraw", nil)
	assert.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "raw-http-val", body["value"])

	// Absolute-deadline key: remaining TTL matches the original deadline.
	pttl = tcpCmd(t, addr2, []string{"PTTL", "keep-abs"})
	expectedRemaining := deadlineMS - time.Now().UnixMilli()
	assert.InDelta(t, float64(expectedRemaining), float64(pttl.Int), 2000,
		"absolute deadline not preserved: expected ~%dms remaining, got %d", expectedRemaining, pttl.Int)
	assert.Less(t, pttl.Int, int64(30_000), "keep-abs TTL was reset to the original TTL: %d", pttl.Int)
	gv = tcpCmd(t, addr2, []string{"GET", "keep-abs"})
	assert.Equal(t, "keep-val", gv.Str)

	// Expired keys must not resurrect.
	gv = tcpCmd(t, addr2, []string{"GET", "fasttcp"})
	assert.Equal(t, byte('$'), gv.Type)
	assert.Equal(t, "", gv.Str)
	assert.Equal(t, int64(-2), tcpCmd(t, addr2, []string{"TTL", "fasttcp"}).Int)
	code, _ = httpJSON(t, http.MethodGet, base2+"/v1/kv/fasthttp", nil)
	assert.Equal(t, http.StatusNotFound, code)

	// Permanent keys stay permanent.
	gv = tcpCmd(t, addr2, []string{"GET", "perm"})
	assert.Equal(t, "permval", gv.Str)
	assert.Equal(t, int64(-1), tcpCmd(t, addr2, []string{"TTL", "perm"}).Int)
	code, body = httpJSON(t, http.MethodGet, base2+"/v1/kv/httpperm", nil)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "perm-http", body["value"])

	// Transactional TTL key survived with its deadline.
	gv = tcpCmd(t, addr2, []string{"GET", "tx1"})
	assert.Equal(t, "val", gv.Str)
	pttl = tcpCmd(t, addr2, []string{"PTTL", "tx1"})
	assert.Greater(t, pttl.Int, int64(30_000), "tx1 TTL lost/reset: %d", pttl.Int)
	assert.LessOrEqual(t, pttl.Int, int64(60_500))

	// Every key written during the rewrite window is present with its value.
	missing := 0
	for key, val := range expectedRW {
		got, err := s2.Get(key)
		if err != nil || got != val {
			missing++
			t.Errorf("rewrite-era key %s: got=%v err=%v want=%q", key, got, err, val)
		}
	}
	assert.Equal(t, 0, missing, "rewrite-window writes lost after restart")

	// 4*120 TCP + 2*100 HTTP = 680 attempted writes; every acknowledged
	// write is verified after restart above.
	assert.GreaterOrEqual(t, len(expectedRW), 650)
}

// startStackWithStore starts servers around an already-created store.
func startStackWithStore(t *testing.T, dir string, s *store.Store) *stack {
	t.Helper()
	tcpSrv := server.NewTCPServer(s, &server.Config{ClientTimeout: 30 * time.Second}, pubsub.New())
	tcpLn, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	tcpAddr := tcpLn.Addr().String()
	require.NoError(t, tcpLn.Close())
	require.NoError(t, tcpSrv.Start(tcpAddr))

	httpSrv := server.NewHTTPServer(s, "")
	httpLn, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	httpAddr := httpLn.Addr().String()
	require.NoError(t, httpLn.Close())
	go func() {
		if err := httpSrv.Start(httpAddr); err != nil && err != http.ErrServerClosed {
			t.Errorf("http server error: %v", err)
		}
	}()
	require.Eventually(t, func() bool {
		c, err := net.DialTimeout("tcp", httpAddr, 50*time.Millisecond)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	}, 2*time.Second, 20*time.Millisecond)

	return &stack{s: s, tcp: tcpSrv, http: httpSrv, tcpAddr: tcpAddr, httpBase: "http://" + httpAddr}
}

// TestRewriteConcurrentNoLoss stresses RewriteAOF against concurrent writers
// and verifies that replaying the resulting AOF reproduces the exact key set
// and values of the quiesced live store.
func TestRewriteConcurrentNoLoss(t *testing.T) {
	dir := t.TempDir()
	aofPath := filepath.Join(dir, "appendonly.aof")
	s := store.New(&store.StoreConfig{AOFPath: aofPath})
	// everysec (plus per-write bufio flush) keeps the 1600-write stress run
	// fast; ClosePersistence below performs the final flush+fsync.
	require.NoError(t, s.EnableAOF(aofPath, store.FsyncEverySec))

	for i := 0; i < 100; i++ {
		require.NoError(t, s.Set(fmt.Sprintf("base-%d", i), fmt.Sprintf("v%d", i), nil))
	}
	far := time.Now().Add(2 * time.Hour)
	require.NoError(t, s.Set("ttl-base", "ttlv", &far))

	var wg sync.WaitGroup
	var mu sync.Mutex
	written := map[string]string{}
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				key := fmt.Sprintf("rw-%d-%d", g, i)
				val := fmt.Sprintf("val-%d-%d", g, i)
				var exp *time.Time
				if i%25 == 0 {
					// Long deadline so stress-run scheduling never expires
					// the TTL-marked keys before replay verification.
					at := time.Now().Add(2 * time.Hour)
					exp = &at
				}
				_ = s.Set(key, val, exp)
				mu.Lock()
				written[key] = val
				mu.Unlock()
			}
		}(g)
	}

	rewriteErr := make(chan error, 1)
	go func() {
		time.Sleep(20 * time.Millisecond)
		rewriteErr <- s.RewriteAOF()
	}()
	wg.Wait()
	require.NoError(t, <-rewriteErr)
	require.NoError(t, s.ClosePersistence())

	s2 := store.New(&store.StoreConfig{})
	require.NoError(t, s2.LoadAOF(aofPath))

	for key, val := range written {
		got, err := s2.Get(key)
		require.NoError(t, err, "key %s missing after rewrite replay", key)
		assert.Equal(t, val, got)
	}
	for i := 0; i < 100; i++ {
		got, err := s2.Get(fmt.Sprintf("base-%d", i))
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf("v%d", i), got)
	}
	gotTTL, err := s2.Get("ttl-base")
	require.NoError(t, err)
	assert.Equal(t, "ttlv", gotTTL)

	srcSet := map[string]struct{}{}
	for _, k := range s.Keys("*") {
		srcSet[k] = struct{}{}
	}
	dstSet := map[string]struct{}{}
	for _, k := range s2.Keys("*") {
		dstSet[k] = struct{}{}
	}
	assert.Equal(t, srcSet, dstSet, "rewritten AOF key set must match live key set")

	// The rewritten file must itself be replayable a second time.
	s3 := store.New(&store.StoreConfig{})
	require.NoError(t, s3.LoadAOF(aofPath))
	assert.Equal(t, len(dstSet), len(s3.Keys("*")))
}

// TestRewriteSnapshotPreservesAbsoluteDeadlines checks that a rewrite encodes
// exact deadlines (PXAT/PEXPIREAT), not floored relative seconds.
func TestRewriteSnapshotPreservesAbsoluteDeadlines(t *testing.T) {
	dir := t.TempDir()
	aofPath := filepath.Join(dir, "appendonly.aof")
	s := store.New(&store.StoreConfig{AOFPath: aofPath})
	require.NoError(t, s.EnableAOF(aofPath, store.FsyncAlways))

	deadline := time.Now().Add(5 * time.Second).Truncate(time.Millisecond)
	require.NoError(t, s.Set("k1", "v1", &deadline))
	require.NoError(t, s.Set("k2", "v2", nil))
	created, err := s.HSet("h", "f", "x")
	require.NoError(t, err)
	require.True(t, created)
	require.True(t, s.ExpireAt("h", deadline))
	require.NoError(t, s.RewriteAOF())
	require.NoError(t, s.ClosePersistence())

	s2 := store.New(&store.StoreConfig{})
	require.NoError(t, s2.LoadAOF(aofPath))

	d1, ok := s2.ExpiresAt("k1")
	require.True(t, ok)
	require.NotNil(t, d1)
	assert.Equal(t, deadline.UnixMilli(), d1.UnixMilli())

	dh, ok := s2.ExpiresAt("h")
	require.True(t, ok)
	require.NotNil(t, dh)
	assert.Equal(t, deadline.UnixMilli(), dh.UnixMilli())

	d2, ok := s2.ExpiresAt("k2")
	require.True(t, ok)
	assert.Nil(t, d2)

	// And the AOF text must use the absolute encoding.
	data, err := os.ReadFile(aofPath)
	require.NoError(t, err)
	assert.Contains(t, string(data), "PXAT")
	assert.Contains(t, string(data), "PEXPIREAT")
}

// TestLegacyPersistenceFilesLoad verifies files written by the pre-fix version
// (RDB v1 binary format and relative-EX / plain AOF records) load without
// error and without losing data.
func TestLegacyPersistenceFilesLoad(t *testing.T) {
	dir := t.TempDir()

	// Legacy AOF: old relative EX encoding and plain SET records.
	legacyAOF := filepath.Join(dir, "legacy.aof")
	var buf bytes.Buffer
	for _, cmd := range [][]string{
		{"SET", "legacy-str", "hello"},
		{"SET", "legacy-ttl", "tv", "EX", "60"},
		{"SET", "legacy-tx", "txval"},
		{"HSET", "legacy-h", "f1", "v1"},
		{"RPUSH", "legacy-l", "a", "b", "c"},
		{"DEL", "gone"},
	} {
		buf.Write(resp.FormatCommand(cmd))
	}
	require.NoError(t, os.WriteFile(legacyAOF, buf.Bytes(), 0o644))

	s := store.New(&store.StoreConfig{})
	require.NoError(t, s.LoadAOF(legacyAOF))

	v, err := s.Get("legacy-str")
	require.NoError(t, err)
	assert.Equal(t, "hello", v)
	v, err = s.Get("legacy-tx")
	require.NoError(t, err)
	assert.Equal(t, "txval", v)
	ttl := s.TTL("legacy-ttl")
	assert.True(t, ttl > 50*time.Second && ttl <= 60*time.Second, "legacy EX replay TTL=%v", ttl)
	hv, err := s.HGet("legacy-h", "f1")
	require.NoError(t, err)
	assert.Equal(t, "v1", hv)
	lr, err := s.LRange("legacy-l", 0, -1)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b", "c"}, lr)

	// Legacy RDB v1 produced through the unchanged on-disk format.
	rdbPath := filepath.Join(dir, "legacy.rdb")
	old := store.New(&store.StoreConfig{})
	future := time.Now().Add(2 * time.Hour)
	require.NoError(t, old.Set("rdb-key", "rdb-val", nil))
	require.NoError(t, old.Set("rdb-ttl", "rdb-ttl-val", &future))
	require.NoError(t, old.SaveRDB(rdbPath))

	s2 := store.New(&store.StoreConfig{})
	require.NoError(t, s2.LoadRDB(rdbPath))
	rv, err := s2.Get("rdb-key")
	require.NoError(t, err)
	assert.Equal(t, "rdb-val", rv)
	rv, err = s2.Get("rdb-ttl")
	require.NoError(t, err)
	assert.Equal(t, "rdb-ttl-val", rv)
	assert.True(t, s2.TTL("rdb-ttl") > 90*time.Minute)

	// Hand-crafted minimal v1 RDB with a raw string entry (no expiry), to
	// exercise the reader against bytes independent of the current writer.
	rawPath := filepath.Join(dir, "raw.rdb")
	var raw bytes.Buffer
	raw.WriteString("KACHE")
	raw.WriteByte(1)
	writeRawEntry := func(key, val string) {
		var lb [4]byte
		binary.BigEndian.PutUint32(lb[:], uint32(len(key)))
		raw.Write(lb[:])
		raw.WriteString(key)
		raw.WriteByte(0) // type string
		binary.BigEndian.PutUint32(lb[:], uint32(len(val)))
		raw.Write(lb[:])
		raw.WriteString(val)
		raw.WriteByte(0) // no expiry
	}
	writeRawEntry("raw-key", "raw-value")
	require.NoError(t, os.WriteFile(rawPath, raw.Bytes(), 0o644))

	s3 := store.New(&store.StoreConfig{})
	require.NoError(t, s3.LoadRDB(rawPath))
	rv, err = s3.Get("raw-key")
	require.NoError(t, err)
	assert.Equal(t, "raw-value", rv)
}

// TestTCPServerGracefulDrainAndRefusal verifies the shutdown ordering on a
// live TCP server: after Shutdown starts, new connections are refused while
// an in-flight slow command still receives its reply.
func TestTCPServerGracefulDrainAndRefusal(t *testing.T) {
	tcpSrv, addr := setupTCPServer(t)

	slow, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer slow.Close()
	_, err = slow.Write(resp.FormatCommand([]string{"DEBUG", "SLEEP", "1.5"}))
	require.NoError(t, err)

	// Let the handler enter the (sleeping) dispatch.
	time.Sleep(300 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutErr := make(chan error, 1)
	go func() { shutErr <- tcpSrv.Shutdown(ctx) }()

	// Wait for the listener to close; probes before that may still connect.
	probeDeadline := time.Now().Add(3 * time.Second)
	refused := false
	for time.Now().Before(probeDeadline) {
		c, dErr := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if dErr != nil {
			refused = true
			break
		}
		_ = c.Close()
		time.Sleep(20 * time.Millisecond)
	}
	require.True(t, refused, "new TCP connections must be refused once shutdown begins")

	// Every further attempt is refused while the drain is in progress.
	for i := 0; i < 5; i++ {
		c, dErr := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		assert.Error(t, dErr, "dial %d during shutdown should fail", i)
		if c != nil {
			_ = c.Close()
		}
	}

	// The in-flight command must complete and its response be readable
	// (no connection reset).
	require.NoError(t, slow.SetReadDeadline(time.Now().Add(6*time.Second)))
	reply, pErr := resp.Parse(bufio.NewReader(slow))
	require.NoError(t, pErr, "in-flight request response was cut off: %v", pErr)
	assert.Equal(t, byte('+'), reply.Type)
	assert.Equal(t, "OK", reply.Str)

	select {
	case err := <-shutErr:
		assert.NoError(t, err)
	case <-time.After(8 * time.Second):
		t.Fatal("TCP Shutdown did not return within the deadline")
	}
}
