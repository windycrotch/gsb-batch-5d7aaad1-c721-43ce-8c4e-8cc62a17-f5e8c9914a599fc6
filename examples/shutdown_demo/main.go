// Command shutdown_demo is a local, self-checking sample for the einx
// shutdown / panic-recovery / RPC-failure fixes.
//
// It drives the REAL framework entry points exactly like a game server main:
//
//	import "github.com/Cyinx/einx"
//	m := einx.GetModule("demo")
//	m.(module.ModuleRouter).RegisterHandler(...)
//	m.(module.ModuleRouter).RegisterRpcHandler(...)
//	module.Start()          // launches the worker goroutine(s)
//	... traffic ...
//	module.Close()          // bounded drain + wait for workers
//
// Run the automated three-scenario verification from the repository root:
//
//	go run ./examples/shutdown_demo check
//
// Or run the interactive signal-shutdown demo (press Ctrl-C to stop):
//
//	go run ./examples/shutdown_demo serve
//
// The check mode exits with code 0 when every scenario passes and non-zero
// otherwise. Every blocking wait in the sample has a deadline, so a regression
// in the shutdown path makes the sample fail fast instead of hanging.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Cyinx/einx"
	"github.com/Cyinx/einx/event"
	"github.com/Cyinx/einx/module"
	"github.com/Cyinx/einx/slog"
)

type recorder struct {
	mu     sync.Mutex
	values []int
}

func (r *recorder) add(v int) {
	r.mu.Lock()
	r.values = append(r.values, v)
	r.mu.Unlock()
}

func (r *recorder) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.values)
}

func (r *recorder) snapshot() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]int, len(r.values))
	copy(out, r.values)
	return out
}

type checkSuite struct {
	failures int
}

func (c *checkSuite) check(cond bool, format string, args ...interface{}) {
	if cond {
		fmt.Printf("  [PASS] %s\n", fmt.Sprintf(format, args...))
		return
	}
	c.failures++
	fmt.Printf("  [FAIL] %s\n", fmt.Sprintf(format, args...))
}

func waitUntil(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

// statsOf exposes the module's observability counters through the public
// exported method (the concrete type is unexported, the method is exported).
func statsOf(m module.Module) module.ShutdownStats {
	if sp, ok := m.(interface{ Stats() module.ShutdownStats }); ok {
		return sp.Stats()
	}
	return module.ShutdownStats{}
}

// closeModule closes one module through the ModuleWoker entry and enforces a
// deadline on the Close call itself.
func closeModule(m module.Module, timeout time.Duration) (time.Duration, bool) {
	done := make(chan struct{})
	start := time.Now()
	go func() {
		m.(module.ModuleWoker).Close()
		close(done)
	}()
	select {
	case <-done:
		return time.Since(start), true
	case <-time.After(timeout):
		return time.Since(start), false
	}
}

func runCheck() int {
	slog.SetLogPath("log/shutdown_demo")
	module.ModuleCloseTimeout = 5 * time.Second

	cs := &checkSuite{}
	fmt.Println("=== einx 停机链路本地样例自检 ===")

	// ------------------------------------------------------------------
	// 场景 1：停机排空 —— Close 时已入队事件全部按序处理完。
	// ------------------------------------------------------------------
	fmt.Println("\n[场景 1] 停机排空（drain on close）")
	drainM := einx.GetModule("demo_drain")
	drainRec := &recorder{}
	ready1 := make(chan struct{}, 1)
	drainM.(module.ModuleRouter).RegisterHandler(9101, func(ctx module.Context, data interface{}) {
		if v, ok := data.(int); ok && v == 0 {
			select {
			case ready1 <- struct{}{}:
			default:
			}
			return
		}
		// 轻微耗时制造积压，验证批量排空。
		time.Sleep(800 * time.Microsecond)
		drainRec.add(data.(int))
	})
	drainM.(event.EventReceiver).PostData(event.EVENT_TCP_READ_MSG, 9101, nil, 0)

	// ------------------------------------------------------------------
	// 场景 2：panic 后继续处理 —— 处理函数 panic 不杀死工作协程。
	// ------------------------------------------------------------------
	fmt.Println("[场景 2] panic 后继续处理（recover per event）")
	panicM := einx.GetModule("demo_panic")
	panicRec := &recorder{}
	ready2 := make(chan struct{}, 1)
	panicM.(module.ModuleRouter).RegisterHandler(9201, func(ctx module.Context, data interface{}) {
		v := data.(int)
		if v == 0 {
			select {
			case ready2 <- struct{}{}:
			default:
			}
			return
		}
		if v == -1 {
			panic("demo: 故意触发的消息处理 panic")
		}
		panicRec.add(v)
	})
	panicM.(event.EventReceiver).PostData(event.EVENT_TCP_READ_MSG, 9201, nil, 0)

	// ------------------------------------------------------------------
	// 场景 3：RPC 等待失败 —— 正常 RPC 往返；panic/未注册/关闭竞争
	// 都返回明确结果，调用方不再无限等待。
	// ------------------------------------------------------------------
	fmt.Println("[场景 3] RPC 等待失败（explicit result）")
	rpcM := einx.GetModule("demo_rpc")
	ready3 := make(chan struct{}, 1)
	rpcM.(module.ModuleRouter).RegisterHandler(9301, func(ctx module.Context, data interface{}) {
		select {
		case ready3 <- struct{}{}:
		default:
		}
	})
	rpcM.(module.ModuleRouter).RegisterRpcHandler("echo", func(ctx module.Context, args *module.ArgsVar) {
		ctx.Done(args.Read(0))
	})
	rpcM.(module.ModuleRouter).RegisterRpcHandler("boom", func(ctx module.Context, args *module.ArgsVar) {
		panic("demo: RPC 处理函数 panic")
	})
	rpcM.(event.EventReceiver).PostData(event.EVENT_TCP_READ_MSG, 9301, nil, 0)

	// 真实进程入口：启动所有已注册模块的工作协程。
	module.Start()

	cs.check(<-waitChan(ready1, 5*time.Second), "drain 模块工作协程已启动")
	cs.check(<-waitChan(ready2, 5*time.Second), "panic 模块工作协程已启动")
	cs.check(<-waitChan(ready3, 5*time.Second), "rpc 模块工作协程已启动")

	// --- 场景 1 流量：300 个事件（跨多个 128 批量）---
	const drainN = 300
	for i := 1; i <= drainN; i++ {
		drainM.(event.EventReceiver).PostData(event.EVENT_TCP_READ_MSG, 9101, nil, i)
	}
	elapsed, ok := closeModule(drainM, 10*time.Second)
	cs.check(ok, "场景1: Drain 模块 Close 在 10s 内返回（耗时 %v）", elapsed)
	// Close 等待 worker 退出（含排空），此时记录应完整且有序。
	got := drainRec.snapshot()
	ordered := len(got) == drainN
	if ordered {
		for i, v := range got {
			if v != i+1 {
				ordered = false
				break
			}
		}
	}
	cs.check(ordered, "场景1: %d/%d 个已入队事件被按序处理完（stats=%+v）", len(got), drainN, statsOf(drainM))

	// --- 场景 2 流量：交错 panic 标记 ---
	seq := []int{1, 2, -1, 3, -1, 4, 5, -1, 6}
	for _, v := range seq {
		panicM.(event.EventReceiver).PostData(event.EVENT_TCP_READ_MSG, 9201, nil, v)
	}
	cs.check(waitUntil(5*time.Second, func() bool { return panicRec.len() == 6 }),
		"场景2: panic 之后的 6 个正常事件全部继续处理（实际 %d）", panicRec.len())
	cs.check(panicRec.snapshot() != nil && equalInts(panicRec.snapshot(), []int{1, 2, 3, 4, 5, 6}),
		"场景2: 处理顺序保持为 [1 2 3 4 5 6]（实际 %v）", panicRec.snapshot())
	pStats := statsOf(panicM)
	cs.check(pStats.Panics >= 3, "场景2: panic 被计数并恢复（panics=%d）", pStats.Panics)
	elapsed, ok = closeModule(panicM, 5*time.Second)
	cs.check(ok, "场景2: 经历 3 次 panic 后 Close 仍在 5s 内返回（耗时 %v）", elapsed)

	// --- 场景 3：正常 RPC ---
	type rpcResult struct {
		res []interface{}
		err error
	}
	echoCh := make(chan rpcResult, 1)
	go func() {
		res := rpcM.AwaitRpcCall("echo", "hello")
		var e error
		if len(res) == 1 {
			e, _ = res[0].(error)
		}
		echoCh <- rpcResult{res: res, err: e}
	}()
	select {
	case r := <-echoCh:
		cs.check(r.err == nil && len(r.res) == 1 && r.res[0] == "hello",
			"场景3: 正常 RPC 路由到工作协程并返回结果（%#v）", r.res)
	case <-time.After(5 * time.Second):
		cs.check(false, "场景3: 正常 RPC 5s 内未返回")
	}

	// --- 场景 3：panic RPC 明确失败 ---
	boomCh := make(chan rpcResult, 1)
	go func() {
		res := rpcM.AwaitRpcCall("boom", 1)
		var e error
		if len(res) == 1 {
			e, _ = res[0].(error)
		}
		boomCh <- rpcResult{res: res, err: e}
	}()
	select {
	case r := <-boomCh:
		cs.check(r.err != nil && strings.Contains(r.err.Error(), "panic"),
			"场景3: panic RPC 返回明确错误（%v）", r.err)
	case <-time.After(5 * time.Second):
		cs.check(false, "场景3: panic RPC 调用方被永久挂起")
	}

	// --- 场景 3：未注册 RPC 明确失败 ---
	missingRes := rpcM.AwaitRpcCall("no_such_rpc")
	var missingErr error
	if len(missingRes) == 1 {
		missingErr, _ = missingRes[0].(error)
	}
	cs.check(errors.Is(missingErr, module.ErrRpcHandlerNotFound),
		"场景3: 未注册 RPC 返回 ErrRpcHandlerNotFound（%v）", missingErr)

	// --- 场景 3：64 个并发 RPC 与 Close 同时发生，全部有归宿 ---
	const callers = 64
	release := make(chan struct{})
	results := make(chan []interface{}, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-release
			results <- rpcM.AwaitRpcCall("echo", i)
		}(i)
	}
	close(release)
	closeElapsed, closeOK := closeModule(rpcM, 10*time.Second)
	cs.check(closeOK, "场景3: 并发 RPC 投递与 Close 竞争时 Close 在 10s 内返回（耗时 %v）", closeElapsed)

	returned := 0
	shutdownErrs := 0
	normal := 0
	deadline := time.After(10 * time.Second)
	for returned < callers {
		select {
		case res := <-results:
			returned++
			if len(res) == 0 {
				continue
			}
			if e, ok := res[0].(error); ok {
				if errors.Is(e, module.ErrModuleShuttingDown) {
					shutdownErrs++
				}
			} else {
				normal++
			}
		case <-deadline:
			cs.check(false, "场景3: 仅 %d/%d 个竞争 RPC 返回", returned, callers)
			goto doneRace
		}
	}
doneRace:
	wg.Wait()
	cs.check(returned == callers, "场景3: 全部 %d 个并发 RPC 都得到明确结果（正常=%d, 关闭失败=%d，无挂起）",
		callers, normal, shutdownErrs)

	// 包级停机入口收尾：关闭模块表/连接池并等待全局工作协程组（有界）。
	globalDone := make(chan struct{})
	go func() { module.Close(); close(globalDone) }()
	select {
	case <-globalDone:
		fmt.Println("\n[收尾] module.Close() 包级入口已返回，所有工作协程退出。")
	case <-time.After(15 * time.Second):
		cs.check(false, "[收尾] module.Close() 包级入口 15s 未返回")
	}
	slog.Close()

	fmt.Println("\n=== 自检结果 ===")
	if cs.failures == 0 {
		fmt.Println("全部场景通过 ✅  （go test ./... 可运行完整自动化测试）")
		return 0
	}
	fmt.Printf("存在 %d 项失败 ❌\n", cs.failures)
	return 1
}

func runServe() int {
	slog.SetLogPath("log/shutdown_demo")
	module.ModuleCloseTimeout = 5 * time.Second

	m := einx.GetModule("demo_serve")
	rec := &recorder{}
	m.(module.ModuleRouter).RegisterHandler(9401, func(ctx module.Context, data interface{}) {
		rec.add(data.(int))
	})
	m.(module.ModuleRouter).RegisterRpcHandler("ping", func(ctx module.Context, args *module.ArgsVar) {
		ctx.Done("pong")
	})
	module.Start()

	fmt.Println("shutdown_demo serve 模式已启动：模块 demo_serve 正在运行。")
	fmt.Println("可另开终端执行: go run ./examples/shutdown_demo check")
	fmt.Println("按 Ctrl-C 触发停机链路（关闭组件/连接 -> 排空事件 -> 等待工作协程退出）...")

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	sig := <-sigCh
	fmt.Printf("\n收到信号 %v，开始关闭...\n", sig)

	start := time.Now()
	done := make(chan struct{})
	go func() { module.Close(); close(done) }()
	select {
	case <-done:
		fmt.Printf("module.Close 在 %v 内返回；模块处理事件数=%d stats=%+v\n",
			time.Since(start), rec.len(), statsOf(m))
	case <-time.After(15 * time.Second):
		fmt.Println("module.Close 超过 15s 未返回（异常）")
		return 1
	}
	slog.Close()
	fmt.Println("进程即将退出。")
	return 0
}

func main() {
	mode := "check"
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	switch mode {
	case "check":
		os.Exit(runCheck())
	case "serve":
		os.Exit(runServe())
	default:
		fmt.Printf("未知模式 %q；用法: shutdown_demo [check|serve]\n", mode)
		os.Exit(2)
	}
}

// ---- small local helpers (kept dependency-free) ----

func waitChan(ch <-chan struct{}, timeout time.Duration) <-chan bool {
	out := make(chan bool, 1)
	go func() {
		select {
		case <-ch:
			out <- true
		case <-time.After(timeout):
			out <- false
		}
	}()
	return out
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
