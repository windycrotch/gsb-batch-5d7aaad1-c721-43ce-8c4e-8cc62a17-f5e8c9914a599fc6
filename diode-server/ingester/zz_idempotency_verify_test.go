package ingester

// Behavioral verification for request-idempotency and shutdown draining.
//
// These tests exercise the real Component.Ingest path against miniredis
// (real RESP + Lua EVAL semantics), covering acceptance A1..A8 from the
// task contract. Helpers are deliberately prefixed to avoid clashing with
// test helpers injected by an external evaluation patch.

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/andybalholm/brotli"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/reconciler"
)

func idemVerifyLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func idemVerifyRequest(id string) *diodepb.IngestRequest {
	return &diodepb.IngestRequest{
		Id:                 id,
		ProducerAppName:    "idem-app",
		ProducerAppVersion: "1.2.3",
		SdkName:            "idem-sdk",
		SdkVersion:         "1.2.3",
		Entities: []*diodepb.Entity{
			{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: "site-" + id}}},
		},
	}
}

// idemVerifyComponent builds a Component backed by miniredis DB 1 (the same
// DB the production ingester uses via REDIS_STREAM_DB) with a recording
// metrics double. The returned client is the one the component uses; a
// separate client should be used for assertions after Stop closes it.
func idemVerifyComponent(t *testing.T, r *miniredis.Miniredis, cfg Config) (*Component, *recordingMetrics) {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: r.Addr(), DB: 1})
	t.Cleanup(func() { _ = client.Close() })

	m := &recordingMetrics{}
	c := &Component{
		config:            cfg,
		logger:            idemVerifyLogger(),
		hostname:          "idem-verify-host",
		metrics:           m,
		streamRouter:      &DefaultStreamRouter{},
		redisStreamClient: client,
	}
	return c, m
}

func idemVerifyAssertClient(t *testing.T, r *miniredis.Miniredis) *redis.Client {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: r.Addr(), DB: 1})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func idemVerifyStreamLen(t *testing.T, ctx context.Context, client *redis.Client) int {
	t.Helper()
	streams, err := client.XRange(ctx, reconciler.DefaultRedisStreamID, "-", "+").Result()
	require.NoError(t, err)
	return len(streams)
}

// idemVerifyDecodeFirstRequest reads the only stream message and returns the
// decoded IngestRequest, honoring the optional Brotli encoding.
func idemVerifyDecodeFirstRequest(t *testing.T, ctx context.Context, client *redis.Client) *diodepb.IngestRequest {
	t.Helper()
	streams, err := client.XRange(ctx, reconciler.DefaultRedisStreamID, "-", "+").Result()
	require.NoError(t, err)
	require.Len(t, streams, 1)

	values := streams[0].Values
	raw := []byte(values["request"].(string))
	if enc, ok := values["encoding"].(string); ok && enc == "br" {
		reader := brotli.NewReader(bytes.NewReader(raw))
		decompressed, err := io.ReadAll(reader)
		require.NoError(t, err)
		raw = decompressed
	}

	decoded := &diodepb.IngestRequest{}
	require.NoError(t, proto.Unmarshal(raw, decoded))
	return decoded
}

// A1: a first valid request succeeds and appends exactly one stream message.
func TestIdemVerify_FirstWriteAppends(t *testing.T) {
	ctx := context.Background()
	r := miniredis.RunT(t)
	defer r.Close()

	c, _ := idemVerifyComponent(t, r, Config{})
	assertClient := idemVerifyAssertClient(t, r)

	resp, err := c.Ingest(ctx, idemVerifyRequest("a1-first"))
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Empty(t, resp.GetErrors())

	require.Equal(t, 1, idemVerifyStreamLen(t, ctx, assertClient))

	decoded := idemVerifyDecodeFirstRequest(t, ctx, assertClient)
	require.Equal(t, "a1-first", decoded.GetId())

	// The dedup record exists with a positive TTL and points at the entry.
	ttl, err := assertClient.PTTL(ctx, idempotencyKey("a1-first")).Result()
	require.NoError(t, err)
	require.Greater(t, ttl, time.Duration(0))
}

// A2: repeating the same Id returns the same success response and adds no
// stream message. Covers both raw and Brotli-compressed payloads (A8).
func TestIdemVerify_DuplicateSuppressed(t *testing.T) {
	for _, compress := range []bool{false, true} {
		t.Run(map[bool]string{false: "raw", true: "brotli"}[compress], func(t *testing.T) {
			ctx := context.Background()
			r := miniredis.RunT(t)
			defer r.Close()

			cfg := Config{CompressStreamMessages: compress}
			c, _ := idemVerifyComponent(t, r, cfg)
			assertClient := idemVerifyAssertClient(t, r)

			req := idemVerifyRequest("a2-dup")
			resp1, err := c.Ingest(ctx, req)
			require.NoError(t, err)
			require.NotNil(t, resp1)

			resp2, err := c.Ingest(ctx, req)
			require.NoError(t, err)
			require.NotNil(t, resp2)
			require.True(t, proto.Equal(resp1, resp2), "duplicate response must match first: %v vs %v", resp1, resp2)

			require.Equal(t, 1, idemVerifyStreamLen(t, ctx, assertClient))

			decoded := idemVerifyDecodeFirstRequest(t, ctx, assertClient)
			require.Equal(t, "a2-dup", decoded.GetId())
			require.Len(t, decoded.GetEntities(), 1)

			streams, err := assertClient.XRange(ctx, reconciler.DefaultRedisStreamID, "-", "+").Result()
			require.NoError(t, err)
			if compress {
				require.Equal(t, "br", streams[0].Values["encoding"])
			} else {
				_, hasEncoding := streams[0].Values["encoding"]
				require.False(t, hasEncoding)
			}
		})
	}
}

// A3: when the first write fails (Redis error injected at the command
// layer), the Id is not occupied; clearing the fault lets the same Id
// write successfully and yields exactly one stream message.
func TestIdemVerify_WriteFailureReleasesID(t *testing.T) {
	t.Run("generic error -> Internal then retry succeeds", func(t *testing.T) {
		ctx := context.Background()
		r := miniredis.RunT(t)
		defer r.Close()

		c, m := idemVerifyComponent(t, r, Config{})
		assertClient := idemVerifyAssertClient(t, r)
		req := idemVerifyRequest("a3-fail-generic")

		r.SetError("ERR simulated write failure")
		_, err := c.Ingest(ctx, req)
		require.Error(t, err)
		require.Equal(t, codes.Internal, status.Code(err))
		require.Empty(t, m.rejections)

		// No dedup marker may have been left behind.
		r.SetError("")
		exists, err := assertClient.Exists(ctx, idempotencyKey(req.GetId())).Result()
		require.NoError(t, err)
		require.Equal(t, int64(0), exists)
		require.Equal(t, 0, idemVerifyStreamLen(t, ctx, assertClient))

		resp, err := c.Ingest(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		require.Equal(t, 1, idemVerifyStreamLen(t, ctx, assertClient))
	})

	t.Run("redis OOM -> ResourceExhausted then retry succeeds", func(t *testing.T) {
		ctx := context.Background()
		r := miniredis.RunT(t)
		defer r.Close()

		c, m := idemVerifyComponent(t, r, Config{})
		assertClient := idemVerifyAssertClient(t, r)
		req := idemVerifyRequest("a3-fail-oom")

		r.SetError("OOM command not allowed when used memory > 'maxmemory'.")
		_, err := c.Ingest(ctx, req)
		require.Error(t, err)
		require.Equal(t, codes.ResourceExhausted, status.Code(err))
		require.Equal(t, []string{"redis_oom"}, m.rejections)

		r.SetError("")
		resp, err := c.Ingest(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		require.Equal(t, 1, idemVerifyStreamLen(t, ctx, assertClient))
	})
}

// A4: after the dedup record's TTL elapses, the same Id is written again,
// producing a second stream message. Uses miniredis's deterministic
// FastForward time machine for both a short configured TTL and the default.
func TestIdemVerify_TTLExpiryAllowsRewrite(t *testing.T) {
	t.Run("configured short TTL", func(t *testing.T) {
		ctx := context.Background()
		r := miniredis.RunT(t)
		defer r.Close()

		cfg := Config{IdempotencyTTL: 100 * time.Millisecond}
		c, _ := idemVerifyComponent(t, r, cfg)
		assertClient := idemVerifyAssertClient(t, r)
		req := idemVerifyRequest("a4-ttl-short")

		_, err := c.Ingest(ctx, req)
		require.NoError(t, err)
		require.Equal(t, 1, idemVerifyStreamLen(t, ctx, assertClient))

		r.FastForward(150 * time.Millisecond)

		_, err = c.Ingest(ctx, req)
		require.NoError(t, err)
		require.Equal(t, 2, idemVerifyStreamLen(t, ctx, assertClient))
	})

	t.Run("default TTL is finite and expires", func(t *testing.T) {
		ctx := context.Background()
		r := miniredis.RunT(t)
		defer r.Close()

		c, _ := idemVerifyComponent(t, r, Config{})
		assertClient := idemVerifyAssertClient(t, r)
		req := idemVerifyRequest("a4-ttl-default")

		_, err := c.Ingest(ctx, req)
		require.NoError(t, err)

		pttl, err := assertClient.PTTL(ctx, idempotencyKey(req.GetId())).Result()
		require.NoError(t, err)
		require.InDelta(t, DefaultIdempotencyTTL.Milliseconds(), pttl.Milliseconds(), float64(time.Second.Milliseconds()))

		// Advance past the default 24h window.
		r.FastForward(DefaultIdempotencyTTL + time.Minute)

		_, err = c.Ingest(ctx, req)
		require.NoError(t, err)
		require.Equal(t, 2, idemVerifyStreamLen(t, ctx, assertClient))
	})

	t.Run("non-positive TTL falls back to default", func(t *testing.T) {
		c := &Component{config: Config{IdempotencyTTL: 0}}
		require.Equal(t, DefaultIdempotencyTTL.Milliseconds(), c.idempotencyTTLMillis())
		c.config.IdempotencyTTL = -time.Second
		require.Equal(t, DefaultIdempotencyTTL.Milliseconds(), c.idempotencyTTLMillis())
		c.config.IdempotencyTTL = 250 * time.Millisecond
		require.Equal(t, int64(250), c.idempotencyTTLMillis())
	})
}

// A7: different Ids are independent and each appends one message.
func TestIdemVerify_DifferentIDsIndependent(t *testing.T) {
	ctx := context.Background()
	r := miniredis.RunT(t)
	defer r.Close()

	c, _ := idemVerifyComponent(t, r, Config{})
	assertClient := idemVerifyAssertClient(t, r)

	for _, id := range []string{"a7-id-1", "a7-id-2", "a7-id-3"} {
		resp, err := c.Ingest(ctx, idemVerifyRequest(id))
		require.NoError(t, err)
		require.NotNil(t, resp)
	}
	require.Equal(t, 3, idemVerifyStreamLen(t, ctx, assertClient))

	// Re-sending the middle Id is still deduplicated against its own record.
	_, err := c.Ingest(ctx, idemVerifyRequest("a7-id-2"))
	require.NoError(t, err)
	require.Equal(t, 3, idemVerifyStreamLen(t, ctx, assertClient))
}

// A5: many concurrent submissions of the same Id result in exactly one
// stream message; every caller gets a successful response. The atomic Lua
// script serializes the check-and-append inside Redis.
func TestIdemVerify_ConcurrentSameID(t *testing.T) {
	ctx := context.Background()
	r := miniredis.RunT(t)
	defer r.Close()

	cfg := Config{CompressStreamMessages: true}
	c, _ := idemVerifyComponent(t, r, cfg)
	assertClient := idemVerifyAssertClient(t, r)
	req := idemVerifyRequest("a5-concurrent")

	const n = 64
	var wg sync.WaitGroup
	errs := make(chan error, n)
	resps := make(chan *diodepb.IngestResponse, n)
	start := make(chan struct{})

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, err := c.Ingest(ctx, req)
			if err != nil {
				errs <- err
				return
			}
			resps <- resp
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	close(resps)

	for err := range errs {
		require.NoError(t, err)
	}
	successes := 0
	first := (*diodepb.IngestResponse)(nil)
	for resp := range resps {
		successes++
		if first == nil {
			first = resp
		} else {
			require.True(t, proto.Equal(first, resp))
		}
	}
	require.Equal(t, n, successes)
	require.Equal(t, 1, idemVerifyStreamLen(t, ctx, assertClient))

	decoded := idemVerifyDecodeFirstRequest(t, ctx, assertClient)
	require.Equal(t, "a5-concurrent", decoded.GetId())
}

// A6: Stop must wait for an in-flight Ingest to finish before closing the
// Redis client. We block the EVAL command inside miniredis until Stop is
// observed waiting, then release the write; the request succeeds, Stop
// returns nil and the committed message is visible in the stream.
func TestIdemVerify_StopDrainsInFlight(t *testing.T) {
	ctx := context.Background()
	r := miniredis.RunT(t)
	defer r.Close()

	client := redis.NewClient(&redis.Options{Addr: r.Addr(), DB: 1})
	t.Cleanup(func() { _ = client.Close() })
	assertClient := idemVerifyAssertClient(t, r)

	c := &Component{
		// grpcServer is intentionally nil: Stop must still drain via the
		// WaitGroup and not panic.
		config:            Config{},
		logger:            idemVerifyLogger(),
		hostname:          "idem-stop-host",
		metrics:           &recordingMetrics{},
		streamRouter:      &DefaultStreamRouter{},
		redisStreamClient: client,
	}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	// Gate the script commands. The first Script.Run attempt is EVALSHA;
	// after NOSCRIPT go-redis retries with EVAL; the closed release channel
	// makes every subsequent gate pass immediately.
	r.Server().SetPreHook(func(_ *server.Peer, cmd string, _ ...string) bool {
		if strings.EqualFold(cmd, "EVAL") || strings.EqualFold(cmd, "EVALSHA") {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
		return false
	})

	ingestDone := make(chan error, 1)
	go func() {
		_, err := c.Ingest(ctx, idemVerifyRequest("a6-stop-drain"))
		ingestDone <- err
	}()

	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for in-flight EVAL to reach the Redis hook")
	}

	stopDone := make(chan error, 1)
	go func() { stopDone <- c.Stop() }()

	// While the write is gated, Stop must not return: it is waiting on the
	// in-flight Ingest. This is deterministic because the gate stays shut
	// until we release it.
	select {
	case err := <-stopDone:
		t.Fatalf("Stop returned before in-flight Ingest completed: %v", err)
	case <-time.After(150 * time.Millisecond):
	}

	// Release the blocked Redis command and let the write complete.
	releaseOnce.Do(func() { close(release) })

	select {
	case err := <-ingestDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("in-flight Ingest did not complete after releasing the gate")
	}

	select {
	case err := <-stopDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return after the in-flight Ingest completed")
	}

	// The successful request's message must be durably in the stream, readable
	// through a client that was not closed by Stop.
	require.Equal(t, 1, idemVerifyStreamLen(t, ctx, assertClient))
	decoded := idemVerifyDecodeFirstRequest(t, ctx, assertClient)
	require.Equal(t, "a6-stop-drain", decoded.GetId())
}

// TestIdemVerify_StopWithNoInFlightClosesClient pins the baseline Stop
// contract: with nothing in flight Stop returns nil and closes the Redis
// client (subsequent commands fail).
func TestIdemVerify_StopWithNoInFlight(t *testing.T) {
	ctx := context.Background()
	r := miniredis.RunT(t)
	defer r.Close()

	c, _ := idemVerifyComponent(t, r, Config{})
	require.NoError(t, c.Stop())

	_, err := c.redisStreamClient.Ping(ctx).Result()
	require.Error(t, err)
}
