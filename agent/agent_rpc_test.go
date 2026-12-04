package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/tweag/credential-helper/api"
	"github.com/tweag/credential-helper/cache"
)

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func mustErr(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
}

func mustEqual(t *testing.T, want, got string) {
	t.Helper()
	if want != got {
		t.Fatalf("unexpected value:\nwant: %q\ngot:  %q", want, got)
	}
}

func TestInvalidJSON(t *testing.T) {
	ctx := context.Background()
	cachingAgent, lis := setup()
	wg := sync.WaitGroup{}
	wg.Add(1)
	var serveErr error
	go func() {
		defer wg.Done()
		serveErr = cachingAgent.Serve(ctx)
	}()

	// sending invalid JSON
	clientConn := lis.dial()
	_, err := clientConn.Write([]byte("foo"))
	mustNoErr(t, err)

	// expecting a response indicating a failure to decode the request
	responseBuf := make([]byte, 512)
	n, err := clientConn.Read(responseBuf)
	mustNoErr(t, err)
	mustEqual(t, "{\"status\":\"error\",\"payload\":\"invalid json in request\"}\n", string(responseBuf[:n]))

	// sending any message should now fail
	// because the server closes the connection
	// after failing to decode a request
	_, err = clientConn.Write([]byte("{}"))
	mustErr(t, err)

	mustNoErr(t, clientConn.Close())
	// initiate shutdown
	cachingAgent.handleShutdown()

	wg.Wait()
	mustNoErr(t, serveErr)
}

func TestUnknownMessage(t *testing.T) {
	ctx := context.Background()
	cachingAgent, lis := setup()
	wg := sync.WaitGroup{}
	wg.Add(1)
	var serveErr error
	go func() {
		defer wg.Done()
		serveErr = cachingAgent.Serve(ctx)
	}()

	// sending valid JSON with invalid schema
	clientConn := lis.dial()
	_, err := clientConn.Write([]byte("{}"))
	mustNoErr(t, err)

	// expecting a response indicating a an unknown method
	responseBuf := make([]byte, 512)
	n, err := clientConn.Read(responseBuf)
	mustNoErr(t, err)
	mustEqual(t, "{\"status\":\"error\",\"payload\":\"unknown method\"}\n", string(responseBuf[:n]))

	// sending more messages still works
	// because the server keeps the connection open
	_, err = clientConn.Write([]byte("{}"))
	mustNoErr(t, err)
	n, err = clientConn.Read(responseBuf)
	mustNoErr(t, err)
	mustEqual(t, "{\"status\":\"error\",\"payload\":\"unknown method\"}\n", string(responseBuf[:n]))

	mustNoErr(t, clientConn.Close())
	// initiate shutdown
	cachingAgent.handleShutdown()

	wg.Wait()
	mustNoErr(t, serveErr)
}

func TestReadWrite(t *testing.T) {
	ctx := context.Background()
	cachingAgent, lis := setup()
	wg := sync.WaitGroup{}
	wg.Add(1)
	var serveErr error
	go func() {
		defer wg.Done()
		serveErr = cachingAgent.Serve(ctx)
	}()

	futureExpiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	pastExpiry := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)

	// sending a retrieve for a key that does not exist yet
	clientConn := lis.dial()
	_, err := clientConn.Write([]byte("{\"method\":\"retrieve\", \"payload\":\"foo\"}"))
	mustNoErr(t, err)

	// expecting a response indicating a cache miss
	responseBuf := make([]byte, 512)
	n, err := clientConn.Read(responseBuf)
	mustNoErr(t, err)
	mustEqual(t, "{\"status\":\"cache-miss\"}\n", string(responseBuf[:n]))

	// sending a store for a key
	_, err = clientConn.Write([]byte(fmt.Sprintf("{\"method\":\"store\", \"payload\":{\"cacheKey\":\"foo\",\"response\":{\"expires\":%q,\"headers\":{\"x-test\":[\"bar\"]}}}}", futureExpiry)))
	mustNoErr(t, err)
	n, err = clientConn.Read(responseBuf)
	mustNoErr(t, err)
	mustEqual(t, "{\"status\":\"ok\"}\n", string(responseBuf[:n]))

	// sending a retrieve for a key that exists
	_, err = clientConn.Write([]byte("{\"method\":\"retrieve\", \"payload\":\"foo\"}"))
	mustNoErr(t, err)
	n, err = clientConn.Read(responseBuf)
	mustNoErr(t, err)
	// expecting a cached response
	mustEqual(t, fmt.Sprintf("{\"status\":\"ok\",\"payload\":{\"expires\":%q,\"headers\":{\"x-test\":[\"bar\"]}}}\n", futureExpiry), string(responseBuf[:n]))

	// updating a key
	_, err = clientConn.Write([]byte(fmt.Sprintf("{\"method\":\"store\", \"payload\":{\"cacheKey\":\"foo\",\"response\":{\"expires\":%q,\"headers\":{\"x-test\":[\"baz\"]}}}}", futureExpiry)))
	mustNoErr(t, err)
	n, err = clientConn.Read(responseBuf)
	mustNoErr(t, err)
	mustEqual(t, "{\"status\":\"ok\"}\n", string(responseBuf[:n]))

	// retrieving the updated key
	_, err = clientConn.Write([]byte("{\"method\":\"retrieve\", \"payload\":\"foo\"}"))
	mustNoErr(t, err)
	n, err = clientConn.Read(responseBuf)
	mustNoErr(t, err)
	// expecting a cached response
	mustEqual(t, fmt.Sprintf("{\"status\":\"ok\",\"payload\":{\"expires\":%q,\"headers\":{\"x-test\":[\"baz\"]}}}\n", futureExpiry), string(responseBuf[:n]))

	// storing an already expired entry succeeds, ...
	_, err = clientConn.Write([]byte(fmt.Sprintf("{\"method\":\"store\", \"payload\":{\"cacheKey\":\"stale\",\"response\":{\"expires\":%q,\"headers\":{\"x-test\":[\"old\"]}}}}", pastExpiry)))
	mustNoErr(t, err)
	n, err = clientConn.Read(responseBuf)
	mustNoErr(t, err)
	mustEqual(t, "{\"status\":\"ok\"}\n", string(responseBuf[:n]))

	// ... but reading it back is a cache miss, ...
	_, err = clientConn.Write([]byte("{\"method\":\"retrieve\", \"payload\":\"stale\"}"))
	mustNoErr(t, err)
	n, err = clientConn.Read(responseBuf)
	mustNoErr(t, err)
	mustEqual(t, "{\"status\":\"cache-miss\"}\n", string(responseBuf[:n]))

	// ... and it stays a miss on subsequent reads
	_, err = clientConn.Write([]byte("{\"method\":\"retrieve\", \"payload\":\"stale\"}"))
	mustNoErr(t, err)
	n, err = clientConn.Read(responseBuf)
	mustNoErr(t, err)
	mustEqual(t, "{\"status\":\"cache-miss\"}\n", string(responseBuf[:n]))

	// pruning the cache
	_, err = clientConn.Write([]byte("{\"method\":\"prune\"}"))
	mustNoErr(t, err)
	n, err = clientConn.Read(responseBuf)
	mustNoErr(t, err)
	mustEqual(t, "{\"status\":\"ok\"}\n", string(responseBuf[:n]))

	// pruning keeps entries that are still valid
	_, err = clientConn.Write([]byte("{\"method\":\"retrieve\", \"payload\":\"foo\"}"))
	mustNoErr(t, err)
	n, err = clientConn.Read(responseBuf)
	mustNoErr(t, err)
	mustEqual(t, fmt.Sprintf("{\"status\":\"ok\",\"payload\":{\"expires\":%q,\"headers\":{\"x-test\":[\"baz\"]}}}\n", futureExpiry), string(responseBuf[:n]))

	mustNoErr(t, clientConn.Close())
	// initiate shutdown
	cachingAgent.handleShutdown()

	wg.Wait()
	mustNoErr(t, serveErr)
}

func TestShutdown(t *testing.T) {
	ctx := context.Background()
	cachingAgent, lis := setup()
	wg := sync.WaitGroup{}
	wg.Add(1)
	var serveErr error
	go func() {
		defer wg.Done()
		serveErr = cachingAgent.Serve(ctx)
	}()

	// initiate shutdown
	clientConn := lis.dial()
	_, err := clientConn.Write([]byte("{\"method\":\"shutdown\"}"))
	mustNoErr(t, err)
	responseBuf := make([]byte, 512)
	n, err := clientConn.Read(responseBuf)
	mustNoErr(t, err)
	mustEqual(t, "{\"status\":\"ok\"}\n", string(responseBuf[:n]))

	mustNoErr(t, clientConn.Close())

	wg.Wait()
	mustNoErr(t, serveErr)
}

func setup() (CachingAgent, *testListener) {
	return setupWithCache(cache.NewMemCache())
}

func setupWithCache(c api.Cache) (CachingAgent, *testListener) {
	lis := newTestListener()

	return CachingAgent{
		cache:         c,
		lis:           lis,
		shutdownChan:  make(chan struct{}),
		idleTimeout:   -time.Microsecond, // disable idle timeout for test
		pruneInterval: -time.Microsecond, // disable pruning schedule for test
	}, lis
}

type testListener struct {
	connectionQueue chan net.Conn
}

func newTestListener() *testListener {
	return &testListener{
		connectionQueue: make(chan net.Conn),
	}
}

func (l *testListener) dial() net.Conn {
	clientConn, serverConn := net.Pipe()
	l.connectionQueue <- serverConn
	return clientConn
}

func (l *testListener) Accept() (net.Conn, error) {
	conn, ok := <-l.connectionQueue
	if !ok {
		return nil, errors.New("testListener closed")
	}
	return conn, nil
}

func (l *testListener) Close() error {
	close(l.connectionQueue)
	return nil
}

func (l *testListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "testListener", Net: "testNet"}
}
