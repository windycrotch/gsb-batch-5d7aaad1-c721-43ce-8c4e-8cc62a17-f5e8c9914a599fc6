package ingester_test

// End-to-end verification of idempotency through the real gRPC entry
// (bufconn) and a real miniredis Redis protocol endpoint, including the
// Stop-drains-in-flight contract over the gRPC transport.

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	pb "github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/reconciler"
)

func idemGRPCRequest(id string) *pb.IngestRequest {
	return &pb.IngestRequest{
		Id:                 id,
		ProducerAppName:    "idem-grpc-app",
		ProducerAppVersion: "1.0.0",
		SdkName:            "idem-grpc-sdk",
		SdkVersion:         "1.0.0",
		Entities: []*pb.Entity{
			{Entity: &pb.Entity_Site{Site: &pb.Site{Name: "grpc-site-" + id}}},
		},
	}
}

func idemGRPCStreamLen(t *testing.T, ctx context.Context, r *miniredis.Miniredis) int {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: r.Addr(), DB: 1})
	defer func() { _ = client.Close() }()
	streams, err := client.XRange(ctx, reconciler.DefaultRedisStreamID, "-", "+").Result()
	require.NoError(t, err)
	return len(streams)
}

// Duplicate submissions over gRPC return success and keep the stream at one
// message. The test process defaults COMPRESS_STREAM_MESSAGES to the Config
// default (true), so this also exercises the Brotli path through the
// idempotent Lua script end to end.
func TestIdemVerifyGRPC_DuplicateOverGRPC(t *testing.T) {
	ctx := context.Background()
	r := miniredis.RunT(t)
	defer r.Close()

	setupEnv(r.Addr())
	defer teardownEnv()

	component, conn := startTestComponent(ctx, t, r)
	defer func() { _ = conn.Close() }()

	client := pb.NewIngesterServiceClient(conn)
	req := idemGRPCRequest("grpc-dup")

	resp1, err := client.Ingest(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp1)

	resp2, err := client.Ingest(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp2)
	require.Equal(t, resp1.GetErrors(), resp2.GetErrors())

	require.Equal(t, 1, idemGRPCStreamLen(t, ctx, r))

	require.NoError(t, component.Stop())
}

// Concurrent same-Id calls over gRPC produce exactly one stream message and
// all receive successful responses.
func TestIdemVerifyGRPC_ConcurrentSameID(t *testing.T) {
	ctx := context.Background()
	r := miniredis.RunT(t)
	defer r.Close()

	setupEnv(r.Addr())
	defer teardownEnv()

	component, conn := startTestComponent(ctx, t, r)
	defer func() { _ = conn.Close() }()

	client := pb.NewIngesterServiceClient(conn)
	req := idemGRPCRequest("grpc-concurrent")

	const n = 32
	var wg sync.WaitGroup
	errCh := make(chan error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := client.Ingest(ctx, req)
			if err != nil {
				errCh <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	require.Equal(t, 1, idemGRPCStreamLen(t, ctx, r))
	require.NoError(t, component.Stop())
}

// A6 over the real gRPC transport: while an Ingest is blocked inside Redis,
// Stop must not close the client / return early; after the write is released
// the RPC succeeds, Stop returns nil and the message is in the stream.
func TestIdemVerifyGRPC_StopWaitsForInFlight(t *testing.T) {
	ctx := context.Background()
	r := miniredis.RunT(t)
	defer r.Close()

	setupEnv(r.Addr())
	defer teardownEnv()

	component, conn := startTestComponent(ctx, t, r)
	defer func() { _ = conn.Close() }()

	assertClient := redis.NewClient(&redis.Options{Addr: r.Addr(), DB: 1})
	defer func() { _ = assertClient.Close() }()

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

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

	grpcClient := pb.NewIngesterServiceClient(conn)
	rpcDone := make(chan error, 1)
	go func() {
		_, err := grpcClient.Ingest(ctx, idemGRPCRequest("grpc-stop-drain"))
		rpcDone <- err
	}()

	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for blocked Redis script")
	}

	stopDone := make(chan error, 1)
	go func() { stopDone <- component.Stop() }()

	select {
	case err := <-stopDone:
		t.Fatalf("Stop returned while Ingest was still in flight: %v", err)
	case <-time.After(150 * time.Millisecond):
	}

	releaseOnce.Do(func() { close(release) })

	select {
	case err := <-rpcDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("gRPC Ingest did not complete after release")
	}

	select {
	case err := <-stopDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return after in-flight completion")
	}

	streams, err := assertClient.XRange(ctx, reconciler.DefaultRedisStreamID, "-", "+").Result()
	require.NoError(t, err)
	require.Len(t, streams, 1)
}
