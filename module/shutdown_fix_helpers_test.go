package module

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// sfRunSeq gives each test invocation a unique global-registry name so
// repeated runs (-count=N) never reuse a module/pool that a previous
// iteration closed through the package-global maps.
var sfRunSeq uint64

func sfUniqueName(prefix string) string {
	return fmt.Sprintf("%s_%d", prefix, atomic.AddUint64(&sfRunSeq, 1))
}

// sfTestModule bundles a real module with the WaitGroup handed to its Run
// entry. The module is created through the same NewModule constructor used by
// module.GetModule / CreateWorkers and driven through the real Run/Close
// entries (the exact calls module.Start and ModuleWorkerPool.Start make).
type sfTestModule struct {
	t  *testing.T
	m  *module
	wg sync.WaitGroup
}

func sfNewTestModule(t *testing.T, name string) *sfTestModule {
	t.Helper()
	m := NewModule(name).(*module)
	tm := &sfTestModule{t: t, m: m}
	go m.Run(&tm.wg)
	return tm
}

// registerReadyHandler installs a control handler that signals once the
// worker has started consuming events, and returns a channel waited on by the
// test. Pushing the control event happens after Run is launched, so receiving
// from ready proves the real worker loop is live.
func (tm *sfTestModule) armReady(ctrlID ProtoTypeID) <-chan struct{} {
	ready := make(chan struct{}, 1)
	tm.m.RegisterHandler(ctrlID, func(ctx Context, data interface{}) {
		select {
		case ready <- struct{}{}:
		default:
		}
	})
	return ready
}

func (tm *sfTestModule) waitReady(ready <-chan struct{}, timeout time.Duration) {
	tm.t.Helper()
	select {
	case <-ready:
	case <-time.After(timeout):
		tm.t.Fatalf("module [%s] worker did not become ready within %v", tm.m.name, timeout)
	}
}

// closeWithin calls the real Close entry and fails the test if it does not
// return before the deadline.
func (tm *sfTestModule) closeWithin(timeout time.Duration) {
	tm.t.Helper()
	done := make(chan struct{})
	go func() {
		tm.m.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		tm.t.Fatalf("module [%s] Close did not return within %v", tm.m.name, timeout)
	}
}

// waitWorkerGroup waits for the Run WaitGroup (the same accounting the
// production module.Close waits on) to reach zero.
func (tm *sfTestModule) waitWorkerGroup(timeout time.Duration) {
	tm.t.Helper()
	done := make(chan struct{})
	go func() {
		tm.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		tm.t.Fatalf("module [%s] worker WaitGroup did not finish within %v", tm.m.name, timeout)
	}
}

// closeAndWait is the standard deterministic shutdown sequence used by tests.
func (tm *sfTestModule) closeAndWait() {
	tm.t.Helper()
	tm.closeWithin(5 * time.Second)
	tm.waitWorkerGroup(5 * time.Second)
}

func sfWaitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for condition: %s", msg)
}

// sfIntRecorder is a mutex-protected ordered record of handler payloads.
type sfIntRecorder struct {
	mu     sync.Mutex
	values []int
}

func (r *sfIntRecorder) add(v int) {
	r.mu.Lock()
	r.values = append(r.values, v)
	r.mu.Unlock()
}

func (r *sfIntRecorder) snapshot() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]int, len(r.values))
	copy(out, r.values)
	return out
}

func (r *sfIntRecorder) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.values)
}

// sfUseShortCloseTimeout shrinks the safety-net Close timeout for a test and
// restores the previous value afterwards.
func sfUseShortCloseTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := ModuleCloseTimeout
	ModuleCloseTimeout = d
	t.Cleanup(func() { ModuleCloseTimeout = old })
}

// sfAwaitAsync runs AwaitRpcCall on a separate goroutine and returns the result
// channel so tests can enforce their own deadline.
func sfAwaitAsync(m *module, name string, args ...interface{}) <-chan []interface{} {
	ch := make(chan []interface{}, 1)
	go func() {
		ch <- m.AwaitRpcCall(name, args...)
	}()
	return ch
}

func sfMustAwait(t *testing.T, ch <-chan []interface{}, timeout time.Duration) []interface{} {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(timeout):
		t.Fatalf("AwaitRpcCall did not return within %v", timeout)
		return nil
	}
}

func sfResultError(res []interface{}) error {
	if len(res) == 0 {
		return nil
	}
	err, _ := res[0].(error)
	return err
}
