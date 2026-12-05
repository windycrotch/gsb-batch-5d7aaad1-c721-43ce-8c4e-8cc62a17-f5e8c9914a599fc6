package module

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cyinx/einx/event"
)

const sfRpcTestName = "rpc_contract_module"

// TestAwaitRpcNormalRoundTrip verifies the normal RPC path still routes the
// AwaitRpcEventMsg through the real event queue to the worker goroutine and
// that ctx.Done backfills the caller with the handler's result.
func TestAwaitRpcNormalRoundTrip(t *testing.T) {
	sfUseShortCloseTimeout(t, 3*time.Second)

	tm := sfNewTestModule(t, sfRpcTestName+"_ok")
	ready := tm.armReady(9201)
	tm.m.PostData(event.EVENT_TCP_READ_MSG, 9201, nil, 0)
	tm.waitReady(ready, 5*time.Second)

	tm.m.RegisterRpcHandler("echo", func(ctx Context, args *ArgsVar) {
		ctx.Done(args.Read(0))
	})
	tm.m.RegisterRpcHandler("multi", func(ctx Context, args *ArgsVar) {
		ctx.Done(args.Read(0), args.ReadString(1))
	})

	ch := sfAwaitAsync(tm.m, "echo", "hello-rpc")
	res := sfMustAwait(t, ch, 5*time.Second)
	if len(res) != 1 || res[0] != "hello-rpc" {
		t.Fatalf("echo returned %#v", res)
	}

	ch = sfAwaitAsync(tm.m, "multi", 42, "world")
	res = sfMustAwait(t, ch, 5*time.Second)
	if len(res) != 2 || res[0] != 42 || res[1] != "world" {
		t.Fatalf("multi returned %#v", res)
	}

	tm.closeAndWait()
}

// TestAwaitRpcMissingHandlerReturnsError verifies an unregistered rpc name
// produces an explicit ErrRpcHandlerNotFound result instead of blocking the
// caller forever (the original hang).
func TestAwaitRpcMissingHandlerReturnsError(t *testing.T) {
	sfUseShortCloseTimeout(t, 3*time.Second)

	tm := sfNewTestModule(t, sfRpcTestName+"_missing")
	ready := tm.armReady(9202)
	tm.m.PostData(event.EVENT_TCP_READ_MSG, 9202, nil, 0)
	tm.waitReady(ready, 5*time.Second)

	ch := sfAwaitAsync(tm.m, "definitely_not_registered")
	res := sfMustAwait(t, ch, 5*time.Second)
	err := sfResultError(res)
	if !errors.Is(err, ErrRpcHandlerNotFound) {
		t.Fatalf("missing handler result = %#v (err=%v), want ErrRpcHandlerNotFound", res, err)
	}

	tm.closeAndWait()
}

// TestAwaitRpcPanicHandlerReturnsError verifies a panicking rpc handler is
// recovered and the waiting caller receives the panic as an explicit error.
func TestAwaitRpcPanicHandlerReturnsError(t *testing.T) {
	sfUseShortCloseTimeout(t, 3*time.Second)

	tm := sfNewTestModule(t, sfRpcTestName+"_panic")
	ready := tm.armReady(9203)
	tm.m.PostData(event.EVENT_TCP_READ_MSG, 9203, nil, 0)
	tm.waitReady(ready, 5*time.Second)

	tm.m.RegisterRpcHandler("panic_rpc", func(ctx Context, args *ArgsVar) {
		panic(fmt.Sprintf("rpc panic payload %d", args.ReadInt(0)))
	})

	ch := sfAwaitAsync(tm.m, "panic_rpc", 7)
	res := sfMustAwait(t, ch, 5*time.Second)
	err := sfResultError(res)
	if err == nil {
		t.Fatalf("expected error result from panicking rpc, got %#v", res)
	}
	if got := err.Error(); !strings.Contains(got, "panic") || !strings.Contains(got, "7") {
		t.Fatalf("panic error %q does not identify the panic", got)
	}

	// The worker must still be alive and serve a normal rpc afterwards.
	tm.m.RegisterRpcHandler("echo", func(ctx Context, args *ArgsVar) {
		ctx.Done(args.Read(0))
	})
	ch2 := sfAwaitAsync(tm.m, "echo", "after-panic")
	res2 := sfMustAwait(t, ch2, 5*time.Second)
	if len(res2) != 1 || res2[0] != "after-panic" {
		t.Fatalf("rpc after panic returned %#v", res2)
	}

	tm.closeAndWait()
}

// TestAwaitRpcAfterCloseReturnsShutdownError verifies the race where an RPC is
// delivered after Close has closed the enqueue gate: the caller gets
// ErrModuleShuttingDown immediately instead of hanging.
func TestAwaitRpcAfterCloseReturnsShutdownError(t *testing.T) {
	sfUseShortCloseTimeout(t, 3*time.Second)

	tm := sfNewTestModule(t, sfRpcTestName+"_closed")
	ready := tm.armReady(9204)
	tm.m.PostData(event.EVENT_TCP_READ_MSG, 9204, nil, 0)
	tm.waitReady(ready, 5*time.Second)
	tm.closeAndWait()

	// Module is fully stopped and its queue gate is closed.
	ch := sfAwaitAsync(tm.m, "any_rpc", 1)
	res := sfMustAwait(t, ch, 3*time.Second)
	err := sfResultError(res)
	if !errors.Is(err, ErrModuleShuttingDown) {
		t.Fatalf("post-close rpc result = %#v (err=%v), want ErrModuleShuttingDown", res, err)
	}
}

// TestAwaitRpcConcurrentWithCloseAllReturn races many awaiting RPC calls
// against Close. Every caller must receive a definite result: either the
// normal handler value (if the request was drained) or
// ErrModuleShuttingDown (if rejected at the closed gate). No caller may hang.
func TestAwaitRpcConcurrentWithCloseAllReturn(t *testing.T) {
	sfUseShortCloseTimeout(t, 10*time.Second)

	tm := sfNewTestModule(t, sfRpcTestName+"_race")
	ready := tm.armReady(9205)
	tm.m.RegisterRpcHandler("echo", func(ctx Context, args *ArgsVar) {
		ctx.Done(args.Read(0))
	})
	tm.m.PostData(event.EVENT_TCP_READ_MSG, 9205, nil, 0)
	tm.waitReady(ready, 5*time.Second)

	const callers = 64
	release := make(chan struct{})
	results := make(chan []interface{}, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-release
			results <- tm.m.AwaitRpcCall("echo", i)
		}(i)
	}

	close(release)
	closeDone := make(chan struct{})
	go func() {
		tm.m.Close()
		close(closeDone)
	}()

	select {
	case <-closeDone:
	case <-time.After(15 * time.Second):
		t.Fatal("Close during concurrent RPC did not return within 15s")
	}
	tm.waitWorkerGroup(10 * time.Second)

	got := 0
	deadline := time.After(10 * time.Second)
	for got < callers {
		select {
		case res := <-results:
			got++
			if len(res) == 0 {
				t.Fatalf("rpc caller got empty result: %#v", res)
			}
			if err := sfResultError(res); err != nil {
				if !errors.Is(err, ErrModuleShuttingDown) {
					t.Fatalf("unexpected rpc failure during close race: %v", err)
				}
			}
		case <-deadline:
			t.Fatalf("only %d/%d concurrent RPC callers returned", got, callers)
		}
	}
	wg.Wait()
}

// TestWorkerPoolRpcRoutingReachesWorker verifies fire-and-forget RPC routing
// through a real WorkerPool hash route reaches a registered handler on the
// selected worker goroutine (the original routing path is unchanged).
func TestWorkerPoolRpcRoutingReachesWorker(t *testing.T) {
	sfUseShortCloseTimeout(t, 3*time.Second)

	pool := CreateWorkers(sfUniqueName("rpc_route_pool"), 3)
	var reached int64
	got := make(chan string, 16)
	pool.RegisterRpcHandler("route_ping", func(ctx Context, args *ArgsVar) {
		atomic.AddInt64(&reached, 1)
		got <- args.ReadString(0)
	})
	pool.Start()

	for i := 0; i < 12; i++ {
		pool.RpcCall("route_ping", fmt.Sprintf("msg-%d", i))
	}

	deadline := time.After(5 * time.Second)
	seen := 0
	for seen < 12 {
		select {
		case <-got:
			seen++
		case <-deadline:
			t.Fatalf("only %d/12 routed RPCs reached a worker (reached counter=%d)", seen, atomic.LoadInt64(&reached))
		}
	}

	done := make(chan struct{})
	go func() { pool.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("pool Close hung after rpc routing test")
	}
}
