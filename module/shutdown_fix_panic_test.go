package module

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cyinx/einx/event"
)

const sfPanicMsgID ProtoTypeID = 9101

// TestHandlerPanicContinuesProcessing verifies that a panic inside a message
// handler is recovered at the event boundary: the module keeps processing
// subsequent events in order, the panic is observable in stats/logs, and
// shutdown still completes without any WaitGroup duplication hang.
func TestHandlerPanicContinuesProcessing(t *testing.T) {
	sfUseShortCloseTimeout(t, 3*time.Second)

	tm := sfNewTestModule(t, "test_panic_continue")
	rec := &sfIntRecorder{}
	ready := tm.armReady(sfPanicMsgID - 1)

	panicMarker := -1
	tm.m.RegisterHandler(sfPanicMsgID, func(ctx Context, data interface{}) {
		v := data.(int)
		if v == panicMarker {
			panic("intentional handler panic for shutdown tests")
		}
		rec.add(v)
	})

	tm.m.PostData(event.EVENT_TCP_READ_MSG, sfPanicMsgID-1, nil, 0)
	tm.waitReady(ready, 5*time.Second)

	// Interleave panicking events with normal ones.
	sequence := []int{1, 2, panicMarker, 3, panicMarker, 4, 5, panicMarker, 6}
	for _, v := range sequence {
		tm.m.PostData(event.EVENT_TCP_READ_MSG, sfPanicMsgID, nil, v)
	}

	want := []int{1, 2, 3, 4, 5, 6}
	sfWaitUntil(t, 5*time.Second, func() bool {
		got := rec.snapshot()
		return len(got) == len(want)
	}, "all non-panic events processed after panics")

	got := rec.snapshot()
	for i, v := range want {
		if got[i] != v {
			t.Fatalf("post-panic ordering broken: got %v want %v", got, want)
		}
	}

	stats := tm.m.Stats()
	if stats.Panics < 3 {
		t.Fatalf("expected at least 3 recovered panics, stats=%+v", stats)
	}

	// A final event after all panics must still be handled by the same live
	// worker loop.
	tm.m.PostData(event.EVENT_TCP_READ_MSG, sfPanicMsgID, nil, 7)
	sfWaitUntil(t, 3*time.Second, func() bool { return rec.len() == len(want)+1 }, "event after final panic processed")
	if last := rec.snapshot(); last[len(last)-1] != 7 {
		t.Fatalf("final event not processed last: %v", last)
	}

	// The regression that used to hang Close: restart-on-panic accumulated
	// WaitGroup accounting and the close-state channel could disagree. The
	// worker WG must reach zero promptly after Close.
	tm.closeWithin(5 * time.Second)
	tm.waitWorkerGroup(5 * time.Second)

	finalStats := tm.m.Stats()
	if finalStats.Processed < int64(len(sequence)+1) {
		t.Fatalf("processed counter too low after panic storm: %+v", finalStats)
	}
}

// TestRepeatedPanicsThenCloseIsBounded hammers the panic path many times and
// then closes, asserting Close + WaitGroup return within a tight deadline.
// This is the direct regression test for the duplicate-wait-count hang.
func TestRepeatedPanicsThenCloseIsBounded(t *testing.T) {
	sfUseShortCloseTimeout(t, 2*time.Second)

	tm := sfNewTestModule(t, "test_panic_storm")
	var handled int64
	readyCtrlID := sfPanicMsgID + 100
	stormMsgID := sfPanicMsgID + 10
	ready := tm.armReady(readyCtrlID)

	tm.m.RegisterHandler(stormMsgID, func(ctx Context, data interface{}) {
		v := data.(int)
		if v%7 == 0 {
			panic("storm panic")
		}
		atomic.AddInt64(&handled, 1)
	})

	tm.m.PostData(event.EVENT_TCP_READ_MSG, readyCtrlID, nil, 0)
	tm.waitReady(ready, 5*time.Second)

	for i := 1; i <= 200; i++ {
		tm.m.PostData(event.EVENT_TCP_READ_MSG, stormMsgID, nil, i)
	}

	sfWaitUntil(t, 10*time.Second, func() bool {
		return atomic.LoadInt64(&handled) >= 200-28 // multiples of 7 in 1..200 => 28 panics
	}, "all storm events settled")

	start := time.Now()
	tm.closeWithin(5 * time.Second)
	tm.waitWorkerGroup(5 * time.Second)
	if d := time.Since(start); d > 6*time.Second {
		t.Fatalf("shutdown after panic storm took %v", d)
	}

	if p := tm.m.Stats().Panics; p < 28 {
		t.Fatalf("expected >=28 recovered panics, got %d", p)
	}
}

// TestPanicInRpcHandlerDoesNotKillModule checks panic containment on the RPC
// path and that the waiter gets an explicit error while later RPCs succeed.
func TestPanicInRpcHandlerDoesNotKillModule(t *testing.T) {
	sfUseShortCloseTimeout(t, 3*time.Second)

	tm := sfNewTestModule(t, "test_rpc_panic_continue")
	ready := tm.armReady(sfPanicMsgID + 20)
	tm.m.PostData(event.EVENT_TCP_READ_MSG, sfPanicMsgID+20, nil, 0)
	tm.waitReady(ready, 5*time.Second)

	tm.m.RegisterRpcHandler("boom_rpc", func(ctx Context, args *ArgsVar) {
		panic("rpc handler blew up")
	})
	tm.m.RegisterRpcHandler("ok_rpc", func(ctx Context, args *ArgsVar) {
		ctx.Done(args.Read(0))
	})

	ch := sfAwaitAsync(tm.m, "boom_rpc", 1)
	res := sfMustAwait(t, ch, 5*time.Second)
	err := sfResultError(res)
	if err == nil || !strings.Contains(err.Error(), "rpc handler blew up") {
		t.Fatalf("panic RPC should return explicit panic error, got %#v", res)
	}

	// The module must still serve a normal RPC after the panic.
	ch2 := sfAwaitAsync(tm.m, "ok_rpc", "alive")
	res2 := sfMustAwait(t, ch2, 5*time.Second)
	if len(res2) != 1 || res2[0] != "alive" {
		t.Fatalf("normal RPC after panic returned %#v", res2)
	}

	tm.closeAndWait()
}
