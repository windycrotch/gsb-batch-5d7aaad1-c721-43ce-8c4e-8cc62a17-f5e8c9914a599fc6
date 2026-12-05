# 停机链路与模块间 RPC 可靠性修复说明

本次修复针对 `einx` 游戏服框架在**进程中断停机**、**消息处理 panic 恢复**、
**并发投递与 Close 竞争**以及**模块间 `AwaitRpcCall` 等待**四类问题，
目标是：

- `Close` 在有限时间内一定返回，不会因等待计数与关闭通道状态不一致而永久卡住；
- 关闭开始后，每个已入队事件都有明确归宿：**被处理完**或**在关闭边界被明确丢弃**；
- 消息处理函数 panic 后，模块继续处理后续事件，停机不重复累加等待计数；
- 等待中的 RPC 在目标模块关闭 / handler panic / 未注册时得到**明确结果**，
  正常 RPC 仍按原路由到达工作协程并返回；
- 新增可自动运行的测试，全部通过真实模块入口（`NewModule`+`Run`+`Close`、
  `module.Start()`+`module.Close()`、`CreateWorkers`+`Start`+`Close`、
  `einx.GetModule`+`einx.Close`）触发，而不是只测辅助函数。

---

## 1. 原实现的根因

| 位置 | 原问题 | 后果 |
| --- | --- | --- |
| `module/module.go` `Close()` | `m.closeChan <- true` 向**无缓冲 channel** 阻塞发送，依赖工作协程恰好停在 `select` 接收 | 工作协程已退出 / 正在处理长事件 / 处于重启间隙时，`Close` 永久阻塞 |
| `module/module.go` `recover()` | handler panic 后 `go m.Run(wait)` 重启工作协程；旧协程 `defer wait.Done()` 与新协程 `wait.Add(1)` 跨代交错，且重启后的新协程**不知道关闭信号已被消费**（旧 `closeChan` 已接收完） | 等待计数与关闭通道状态不一致；若 panic 发生在 `doClose`（组件 `Close` 也会 panic）之后，重启的协程成为永不退出的"永生 worker"，`wait_close.Wait()` 永久挂起 |
| `event/ev_queue.go` | 队列没有"关闭写入"边界；关闭信号与队列排空之间没有严格同步 | Close 与并发 `Push` 竞争时，可能有事件落在最后一次排空之后，无人负责 |
| `module/module.go` `handleAwaitRpc` | 未注册 RPC 时只打日志，不回填 `rpcMsg.Await`；handler panic 会绕过尾部回填/回收 | `AwaitRpcCall` 永久阻塞在 `<-rpc_msg.Await`（已用基线测试复现，见下） |
| `module/module_context.go` `Done()` | `c.u <- args` 无缓冲阻塞发送；重复 `Done` 或调用方已放弃时会卡住工作协程 | 单个 RPC 异常可拖死整个模块 worker |
| `module/module_mgr.go` `Close()` | 末尾无界 `wait_close.Wait()` | 任何 worker 异常都会让整个进程停机挂死 |

基线复现（修复前，临时测试，已删除）：
`AwaitRpcCall` 对未注册 RPC、对 panic 的 RPC handler 均在 3s 看门狗后超时失败；
`Close`/`WaitGroup` 在 panic+重启竞争下存在时序相关挂起。

---

## 2. 修复方案

### 2.1 每事件 panic 隔离，不再重启协程（`module/module.go`）

- 工作协程主循环不变（串行消费、批量 `Get`、timer 驱动、`EventQueue` 唤醒），
  但每个事件统一经过 `dispatchEvent`：内部 `defer recover()` 捕获 handler panic，
  记录错误与堆栈，累加 `Panics` 计数，并调用 `failEvent` 做**事件级终态清理**：
  - `*AwaitRpcEventMsg`：向等待方回填一个 `error` 结果（panic 原因），再回收对象；
  - 其余池化消息按原归属 `Reset` 后放回 `sync.Pool`。
- 因为 panic 不再穿透 `Run`，**不再 `go m.Run` 重启协程**，每个模块的
  `Run(*sync.WaitGroup)` 与其调用方 WG 保持严格的一次 `Add(1)` / 一次 `Done()`，
  从根上消除"重复累加等待计数"。
- `handleDataEvent` / `handleRpc` / `handleAwaitRpc` 增加 `defer` 清理
  共享 `ModuleContext` / `ArgsVar`，panic 后共享状态不残留。

### 2.2 确定性的关闭协议与排空边界（`module/module.go` + `event/ev_queue.go`）

每个模块新增生命周期状态：

- `closeCh chan struct{}`：`Close` 中 `sync.Once` 关闭，作为**广播**关闭信号
  （取代原来的无缓冲 `chan bool` 阻塞发送）；
- `workerDone chan struct{}`：`Run` 退出时由 `sync.Once` 关闭；`Close` 等待它，
  但最多等待 `ModuleCloseTimeout`（默认 5s，测试可调小），**保证有限返回**；
- `closing int32` 与原子计数器 `processedCount / droppedCount / panicCount`，
  通过导出的 `Stats() ShutdownStats` 与关闭日志暴露停机可观察性。

关闭顺序（严格建立排空边界）：

1. `Close` 置 `closing=1`；
2. `m.evQueue.BeginClose()`：在队列 `pushMu` 临界区内置 `closed=true`。
   此后 `EventQueue.Push` 返回 `false`；在此之前完成的推送都已进入底层队列；
3. `close(m.closeCh)` 唤醒 worker；
4. worker 在循环的两个关闭观察点（排空后快速检查、`select`）进入
   `shutdownDrain`：把边界前已入队的事件**全部串行处理完**（含跨 128 批量），
   再执行 `doClose`（关闭各 Component / Agent 连接），随后 `Run` 返回；
5. 并发 `Push` 被队列门拒绝后，统一走模块的 `dropClosedEvent`：
   - Await RPC：立即回填 `ErrModuleShuttingDown`（见 2.3）；
   - 其他事件：累加 `Dropped`、打日志、按类型回收。
   于是"处理完"与"明确丢弃"两条归宿都有计数与日志，不存在处理到一半无人负责。

`module.Close()`（包级入口，即 `einx.Close()` 的内核）在遍历
`module_map` 与 `worker_pools_map` 逐个 `Close` 后，对全局 `wait_close`
增加 `waitGroupWaitBounded` 有界等待（同样以 `ModuleCloseTimeout` 为安全阀），
任何残留 wedged worker 都不会让停机链路永久挂起。

### 2.3 RPC 等待方永远得到明确结果

- `AwaitRpcCall` 的结果 channel 改为**容量 1 的缓冲 channel**，并在方法内用
  局部变量 `await` 接收（修复了 race 检测器发现的"worker `Reset` 池化消息
  与调用方重读 `rpcMsg.Await` 字段"的数据竞争 / 读到 nil channel 的隐患）。
- `ModuleContext.Done` 改为非阻塞投递：首次 `Done` 必入缓冲；重复 `Done`
  或迟到结果被安全丢弃，不再可能阻塞 worker。
- 三种失败回填：
  - 目标模块关闭后才投递 / 关闭竞争中被门拒绝 →
    `[]interface{}{module.ErrModuleShuttingDown}`；
  - RPC 名未注册 → `[]interface{}{module.ErrRpcHandlerNotFound}`
    （`handleAwaitRpc` 缺失分支显式 `resolveAwait`）；
  - handler panic → `dispatchEvent` 的 recover 回填
    `fmt.Errorf("module [%s] message handler panic: %v", ...)`。
- 正常 RPC 路径完全不变：`AwaitRpcCall` 仍构造 `AwaitRpcEventMsg` 入本模块
  真实事件队列，由 worker 协程在 `handleAwaitRpc` 中按 `rpcHandlerMap`
  路由到注册的 `RpcHandler`，handler 通过 `ctx.Done(...)` 回传结果。
- `WorkerPool` 接口补充 `Start()/Close()`（具体类型本就实现），
  使连接池式 worker 分片也能通过接口走真实生命周期入口。

### 2.4 顺带修复

- `db/mongodb/mongodb.go` 一处 `slog.LogInfo` 格式串缺少 `%s`
  （Go 新版 `go test` 的 vet printf 检查会让 `go test ./...` 构建失败），已修正。
- `go.mod` 由 `go mod tidy` 补全 `go.sum` 与 mgo 的间接依赖
  （`gopkg.in/yaml.v2`、`gopkg.in/check.v1`）。

---

## 3. 自动化测试

新增测试全部位于仓库内，`go test ./...` 可直接运行：

| 文件 | 覆盖场景 | 触发入口 |
| --- | --- | --- |
| `module/shutdown_fix_drain_test.go` | **停机排空**：250 个事件（跨批量）Close 后按序全部处理；`Close` 幂等；`WorkerPool` 4 分片各排各的队列；**12 生产者 × 60 事件与 Close 竞争**，断言 `processed - 控制事件 + dropped == 总推送数`（每个事件都有归宿） | `NewModule`+`go m.Run(&wg)`+`m.Close()`；`CreateWorkers`+`Start`+`Close` |
| `module/shutdown_fix_panic_test.go` | **panic 后继续处理**：交错 3 次 panic，后续事件按序处理、panic 计数正确；200 事件中 28 次 panic 风暴后 Close/WG 有界返回（重复计数回归）；RPC handler panic 后同模块正常 RPC 仍可用 | 同上真实 `Run/Close` 入口 |
| `module/shutdown_fix_rpc_test.go` | **RPC 等待失败**：正常 echo/多返回值往返；未注册返回 `ErrRpcHandlerNotFound`；panic 返回含 panic 信息的 error；Close 后调用返回 `ErrModuleShuttingDown`；64 个并发 Await 与 Close 竞争全部返回（正常或关闭错误）；`WorkerPool.RpcCall` 哈希路由到达 worker | `AwaitRpcCall` 真实队列/worker 路径 + `CreateWorkers` 路由 |
| `module/shutdown_fix_e2e_test.go`（`package module_test`，外部测试包） | 完整生产链路：`module.GetModule` → 注册 → **`module.Start()`** → 事件/RPC → **`module.Close()`** → 校验排空顺序、stats、关闭后 RPC 快速失败 | 包级公共入口 |
| `shutdown_fix_contract_test.go`（根包 `package einx`） | 顶层入口链路：`einx.GetModule` → `module.Start()` → 流量/RPC → **`einx.Close()`**（内部 `module.Close` + `slog.Close`）在 20s 看门狗内返回且 80 个事件全部排空 | 与游戏服 `main` 相同的收尾调用 |
| `module/shutdown_fix_helpers_test.go` | 测试辅助：就绪同步、带看门狗的 Close/Wait、有序 recorder、结果断言、唯一命名（支持 `-count=N` 重复运行不串全局 map） | — |

运行方式（在仓库根目录）：

```bash
# 全量测试（含根包与 module 包）
go test ./... -count=1

# 只跑本次修复的核心包，带详细输出
go test ./module/ -count=1 -v
go test . -count=1 -v

# 竞态检测（本机有 gcc 时，CGO 开启）
CGO_ENABLED=1 go test -race ./module/ . -count=1

# 重复运行压测时序（测试已做全局状态隔离）
go test ./module/ -count=20
go test . -count=10
```

本环境已验证：`go build ./...` 通过；`go test ./...` 全部 `ok`；
`go test -race ./module/ . -count=3` 无 DATA RACE；`-count=20/10` 重复通过。

> 依赖说明：`go.mod`/`go.sum` 已补全。若在全新环境拉取依赖较慢，可使用镜像：
> `GOPROXY=https://goproxy.cn,direct GOSUMDB=off go mod download`。

---

## 4. 本地样例验证

新增可运行样例 `examples/shutdown_demo/main.go`，它用公共 API 搭建
三个模块并**自检三类场景**，每个阻塞等待都带超时，回归时会快速失败而非挂起。

### 4.1 自动自检（推荐，无需信号交互）

在仓库根目录执行：

```bash
go run ./examples/shutdown_demo check
```

预期输出（节选，末尾退出码为 0）：

```
=== einx 停机链路本地样例自检 ===
[场景 1] 停机排空（drain on close）
[场景 2] panic 后继续处理（recover per event）
[场景 3] RPC 等待失败（explicit result）
  [PASS] drain 模块工作协程已启动
  [PASS] panic 模块工作协程已启动
  [PASS] rpc 模块工作协程已启动
  [PASS] 场景1: Drain 模块 Close 在 10s 内返回（耗时 ...）
  [PASS] 场景1: 300/300 个已入队事件被按序处理完（stats={Processed:301 Dropped:0 Panics:0 Closing:true}）
  [PASS] 场景2: panic 之后的 6 个正常事件全部继续处理（实际 6）
  [PASS] 场景2: 处理顺序保持为 [1 2 3 4 5 6]（实际 [1 2 3 4 5 6]）
  [PASS] 场景2: panic 被计数并恢复（panics=3）
  [PASS] 场景2: 经历 3 次 panic 后 Close 仍在 5s 内返回（耗时 ...）
  [PASS] 场景3: 正常 RPC 路由到工作协程并返回结果（[]interface {}{"hello"}）
  [PASS] 场景3: panic RPC 返回明确错误（module [demo_rpc] message handler panic: ...）
  [PASS] 场景3: 未注册 RPC 返回 ErrRpcHandlerNotFound（einx: rpc handler not registered）
  [PASS] 场景3: 并发 RPC 投递与 Close 竞争时 Close 在 10s 内返回（耗时 ...）
  [PASS] 场景3: 全部 64 个并发 RPC 都得到明确结果（正常=.., 关闭失败=.., 无挂起）
[收尾] module.Close() 包级入口已返回，所有工作协程退出。
=== 自检结果 ===
全部场景通过 ✅
```

说明：场景 1 的 handler 内含一个人为的 `time.Sleep(800µs)` 制造积压，
所以 Close 耗时主要是排空这些睡眠事件（Windows 下睡眠粒度会放大），
去掉睡眠后 Close 为毫秒级；断言余量（10s）充足。运行会在仓库根生成
`log/shutdown_demo/` 日志目录（已加入 `.gitignore`）。

### 4.2 真实信号停机验证（Ctrl-C）

```bash
go run ./examples/shutdown_demo serve
```

启动后按 `Ctrl-C`（Windows 控制台）或 `kill -TERM <pid>`（类 Unix）：

```
shutdown_demo serve 模式已启动：模块 demo_serve 正在运行。
...
按 Ctrl-C 触发停机链路（关闭组件/连接 -> 排空事件 -> 等待工作协程退出）...

收到信号 interrupt，开始关闭...
module.Close 在 ... 内返回；模块处理事件数=... stats={...}
进程即将退出。
```

该模式复刻游戏服 `main` 的信号链路：`signal.Notify` 等待中断 →
`module.Start()` 已启动 worker → 信号后调用包级 `module.Close()`
（有界排空 + 关闭组件 + 等待 worker），进程随即正常结束，不再挂起。

也可以直接验证框架自带的顶层入口组合（与 `game_server_einx` 的 `main.go` 一致）：

```go
einx.Init(einx.LogPath("log/game"))
// ... einx.GetModule / AddTcpServerMgr / 注册 handler ...
einx.Run()   // 内部 console.Run + network.Run + module.Start，并等待 OS 信号
einx.Close() // module.Close() + slog.Close()，本次修复保证有界返回
```

---

## 5. 行为契约与兼容性

- 所有导出 API 签名保持不变：`module.NewModule/GetModule/Start/Close`、
  `ModuleWoker.Run(*sync.WaitGroup)/Close`、`WorkerPool`（仅**新增**
  `Start()/Close()` 接口方法，具体类型原有实现）、`AwaitRpcCall` 返回
  `[]interface{}` 不变。
- 失败结果约定：RPC 失败时 `AwaitRpcCall` 返回的切片首个元素为 `error`，
  可用 `errors.Is(err, module.ErrModuleShuttingDown)` /
  `errors.Is(err, module.ErrRpcHandlerNotFound)` 判定；panic 错误为
  包含 panic 内容的普通 `error`。正常 handler 仍通过 `ctx.Done(...)`
  按原参数回传。
- `ModuleCloseTimeout`（默认 5s）是**安全网**而非正常停机时长：健康模块
  排空在毫秒级完成；只有 handler 永久阻塞等极端情况才会触达超时并记录
  `module [...] worker did not exit within ...` 错误日志，此时 `Close`
  仍按契约返回。
- 日志与计数：停机汇总通过 `slog` 输出
  `module [name] closed. shutdown stats: processed=.. dropped=.. panics=..`，
  可通过 `module.GetModule(name)` 得到的对象断言
  `interface{ Stats() module.ShutdownStats }` 做程序化观察。
