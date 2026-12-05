// Package module_test contains end-to-end tests that exercise the real
// package entry points (module.GetModule -> module.Start -> module.Close),
// exactly the lifecycle the game server uses from its main function.
package module_test

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cyinx/einx/event"
	"github.com/Cyinx/einx/module"
)

// sfE2ERunSeq keeps the global module_map name unique across -count repetitions.
var sfE2ERunSeq uint64

// sfE2ERecorder is a thread-safe ordered payload recorder.
type sfE2ERecorder struct {
	mu     sync.Mutex
	values []int
}

func (r *sfE2ERecorder) add(v int) {
	r.mu.Lock()
	r.values = append(r.values, v)
	r.mu.Unlock()
}

func (r *sfE2ERecorder) snapshot() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]int, len(r.values))
	copy(out, r.values)
	return out
}

// sfStatsProvider is the exported view of the module's shutdown counters.
type sfStatsProvider interface {
	Stats() module.ShutdownStats
}

// TestModuleStartCloseEndToEnd drives the full production chain through the
// public API: GetModule registers handlers, module.Start launches the real
// worker goroutine(s), events and RPCs flow, then module.Close performs the
// bounded drain-and-stop. It asserts drain completeness, panic RPC failure
// delivery, and that Close returns in finite time.
func TestModuleStartCloseEndToEnd(t *testing.T) {
	oldTimeout := module.ModuleCloseTimeout
	module.ModuleCloseTimeout = 5 * time.Second
	t.Cleanup(func() { module.ModuleCloseTimeout = oldTimeout })

	const readyID module.ProtoTypeID = 9300
	const msgID module.ProtoTypeID = 9301
	const rpcEcho = "e2e_echo"
	const rpcBoom = "e2e_boom"
	const rpcMissing = "e2e_missing"

	m := module.GetModule(fmt.Sprintf("zz_e2e_shutdown_module_%d", atomic.AddUint64(&sfE2ERunSeq, 1)))
	router := m.(module.ModuleRouter)
	receiver := m.(event.EventReceiver)

	rec := &sfE2ERecorder{}
	ready := make(chan struct{}, 1)
	router.RegisterHandler(readyID, func(ctx module.Context, data interface{}) {
		select {
		case ready <- struct{}{}:
		default:
		}
	})
	router.RegisterHandler(msgID, func(ctx module.Context, data interface{}) {
		rec.add(data.(int))
	})
	router.RegisterRpcHandler(rpcEcho, func(ctx module.Context, args *module.ArgsVar) {
		ctx.Done(args.Read(0))
	})
	router.RegisterRpcHandler(rpcBoom, func(ctx module.Context, args *module.ArgsVar) {
		panic("e2e rpc boom")
	})

	// The real process entry: launch every registered module worker.
	module.Start()

	receiver.PostData(event.EVENT_TCP_READ_MSG, readyID, nil, 0)
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("module worker did not start within 5s")
	}

	const n = 120
	for i := 1; i <= n; i++ {
		receiver.PostData(event.EVENT_TCP_READ_MSG, msgID, nil, i)
	}

	// Normal RPC through the real queue/worker/Done path.
	echoRes := m.AwaitRpcCall(rpcEcho, "e2e-ok")
	if len(echoRes) != 1 || echoRes[0] != "e2e-ok" {
		t.Fatalf("normal e2e rpc returned %#v", echoRes)
	}

	// Panicking RPC must come back with an explicit error, not hang.
	boomCh := make(chan []interface{}, 1)
	go func() { boomCh <- m.AwaitRpcCall(rpcBoom) }()
	select {
	case res := <-boomCh:
		err, _ := res[0].(error)
		if err == nil {
			t.Fatalf("panicking e2e rpc returned non-error %#v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("panicking e2e rpc hung")
	}

	// Unregistered RPC must return the sentinel failure.
	missingRes := m.AwaitRpcCall(rpcMissing)
	if len(missingRes) != 1 {
		t.Fatalf("missing rpc returned %#v", missingRes)
	}
	if err, ok := missingRes[0].(error); !ok || err != module.ErrRpcHandlerNotFound {
		t.Fatalf("missing rpc result = %#v, want module.ErrRpcHandlerNotFound", missingRes)
	}

	// The production shutdown entry: close all modules and wait for workers.
	closeDone := make(chan struct{})
	go func() {
		module.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(15 * time.Second):
		t.Fatal("module.Close (package entry) did not return within 15s")
	}

	// Close waits for the worker after draining, so all queued messages must
	// have reached the handler.
	got := rec.snapshot()
	if len(got) != n {
		t.Fatalf("e2e drain processed %d/%d events", len(got), n)
	}
	for i, v := range got {
		if v != i+1 {
			t.Fatalf("e2e drain order broken at %d: got %d want %d", i, v, i+1)
		}
	}

	if sp, ok := m.(sfStatsProvider); ok {
		st := sp.Stats()
		if st.Dropped != 0 {
			t.Fatalf("expected zero dropped events in clean e2e shutdown, stats=%+v", st)
		}
		if st.Panics < 1 {
			t.Fatalf("expected the e2e rpc panic to be counted, stats=%+v", st)
		}
		if !st.Closing {
			t.Fatal("module stats should report closing after Close")
		}
	} else {
		t.Fatal("module concrete type does not expose Stats()")
	}

	// After the package Close, a fresh RPC on the stopped module must fail
	// fast with the shutdown sentinel rather than block.
	postClose := make(chan []interface{}, 1)
	go func() { postClose <- m.AwaitRpcCall(rpcEcho, 1) }()
	select {
	case res := <-postClose:
		err, _ := res[0].(error)
		if err != module.ErrModuleShuttingDown {
			t.Fatalf("post-close rpc = %#v, want ErrModuleShuttingDown", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RPC after package Close hung")
	}
}
