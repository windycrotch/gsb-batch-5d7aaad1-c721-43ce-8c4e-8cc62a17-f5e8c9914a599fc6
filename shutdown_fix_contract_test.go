package einx

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cyinx/einx/event"
	"github.com/Cyinx/einx/module"
	"github.com/Cyinx/einx/slog"
)

// sfRootRunSeq keeps the global module_map name unique across -count repetitions.
var sfRootRunSeq uint64

// TestEinxCloseChainShutdownContract drives the public einx facade through
// the same shutdown tail the example game server uses: einx.GetModule ->
// register -> module.Start -> traffic -> einx.Close (which calls
// module.Close and then closes the logger). It proves the top-level entry
// returns in bounded time and that queued events are drained and RPC
// failures are delivered.
func TestEinxCloseChainShutdownContract(t *testing.T) {
	// Route the async logger at a temp directory so slog.Close can drain its
	// writer instead of blocking on the uninitialized init channel.
	slog.SetLogPath(t.TempDir())
	oldTimeout := module.ModuleCloseTimeout
	module.ModuleCloseTimeout = 5 * time.Second
	t.Cleanup(func() { module.ModuleCloseTimeout = oldTimeout })

	const readyID ProtoTypeID = 8101
	const msgID ProtoTypeID = 8102
	const rpcEcho = "root_echo"
	const rpcBoom = "root_boom"

	m := GetModule(fmt.Sprintf("root_contract_module_%d", atomic.AddUint64(&sfRootRunSeq, 1)))
	router := m.(module.ModuleRouter)
	receiver := m.(event.EventReceiver)

	var mu sync.Mutex
	var got []int
	rec := func(v int) {
		mu.Lock()
		got = append(got, v)
		mu.Unlock()
	}

	ready := make(chan struct{}, 1)
	router.RegisterHandler(readyID, func(ctx Context, data interface{}) {
		select {
		case ready <- struct{}{}:
		default:
		}
	})
	router.RegisterHandler(msgID, func(ctx Context, data interface{}) {
		rec(data.(int))
	})
	router.RegisterRpcHandler(rpcEcho, func(ctx Context, args *ArgsVar) {
		ctx.Done(args.Read(0))
	})
	router.RegisterRpcHandler(rpcBoom, func(ctx Context, args *ArgsVar) {
		panic("root rpc boom")
	})

	module.Start()

	receiver.PostData(event.EVENT_TCP_READ_MSG, readyID, nil, 0)
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("root module worker did not start")
	}

	const n = 80
	for i := 1; i <= n; i++ {
		receiver.PostData(event.EVENT_TCP_READ_MSG, msgID, nil, i)
	}

	if res := m.AwaitRpcCall(rpcEcho, "root-ok"); len(res) != 1 || res[0] != "root-ok" {
		t.Fatalf("root normal rpc returned %#v", res)
	}

	boomCh := make(chan []interface{}, 1)
	go func() { boomCh <- m.AwaitRpcCall(rpcBoom) }()
	select {
	case res := <-boomCh:
		if err, _ := res[0].(error); err == nil {
			t.Fatalf("root panic rpc returned %#v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("root panic rpc hung")
	}

	// The production shutdown entry: einx.Close -> module.Close -> slog.Close.
	closeDone := make(chan struct{})
	go func() {
		Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(20 * time.Second):
		t.Fatal("einx.Close did not return within 20s")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != n {
		t.Fatalf("root chain drained %d/%d events", len(got), n)
	}
	for i, v := range got {
		if v != i+1 {
			t.Fatalf("root drain order broken at %d: got %d want %d", i, v, i+1)
		}
	}
}
