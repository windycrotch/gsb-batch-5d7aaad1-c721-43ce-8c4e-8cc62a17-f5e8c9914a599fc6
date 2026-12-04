# Kache 写入—持久化—重启恢复 验证样例

本目录包含围绕「写入 → 持久化 → 重启恢复」主链路的本地验证材料。

## 1. Go 集成/单元测试（权威、确定性）

新增测试位于 `../tests/recovery_pipeline_test.go`，覆盖：

| 测试 | 验证内容 |
| --- | --- |
| `TestRecoveryPipelineTTLAndRewrite` | 真实 TCP+HTTP 双入口栈：TCP `SET EX` / `PXAT`、HTTP query 与 JSON envelope TTL、`MULTI/EXEC SET EX`；短 TTL 键过期；`BGREWRITEAOF` 与 680 个并发写；优雅停机 + RDB 落盘；全新 store 加载 RDB+AOF 重启后逐键核对值与 TTL（绝对截止时刻 ±1.5s，过期键不复活，重写窗口写入零丢失） |
| `TestRewriteConcurrentNoLoss` | 8 个写 goroutine × 200 键与一次 `RewriteAOF` 屏障协议并发；重写后回放 AOF 的键集合/值与停机前内存集合完全一致；重写产物可二次回放 |
| `TestRewriteSnapshotPreservesAbsoluteDeadlines` | 重写产物使用 `PXAT`/`PEXPIREAT` 绝对时间戳，毫秒级截止时刻原样恢复 |
| `TestLegacyPersistenceFilesLoad` | 改造前格式：旧版 RDB v1（含手工构造的裸记录）与旧版 AOF（`SET ... EX 60`、无过期的事务 SET、HSET/RPUSH）均可加载且数据不丢、启动不失败 |
| `TestTCPServerGracefulDrainAndRefusal` | 真实 TCP 服务器：`Shutdown` 开始后新连接全部被拒绝；在途 `DEBUG SLEEP 1.5` 请求仍收到完整 `+OK` 响应，无连接重置 |

运行：

```bash
# 在仓库根目录（离线沙箱可加 GOMODCACHE/GOPROXY，见 run_e2e.sh）
go test ./tests/ -run 'TestRecoveryPipeline|TestRewrite|TestLegacy|TestTCPServerGraceful' -v -count=1
go test ./... -count=1          # 全量回归
go test -race ./...             # 竞态检测（Windows 需 gcc，本机 MinGW 可用）
```

## 2. 真实二进制端到端脚本

`e2e_check.py` 仅使用 Python 标准库，编译并启动真实 `kache` 进程，走完整
「双入口写 TTL → 并发重写 → 信号优雅停机 → 同目录重启 → 核对 → 停机拒绝/在途响应探测」流程：

```bash
bash verify/run_e2e.sh
# 或手动：
go build -o verify/run/kache-e2e.exe .
python verify/e2e_check.py --exe verify/run/kache-e2e.exe --workdir verify/run/data
```

- POSIX 下向进程组发送 `SIGTERM`；Windows 下发送 `CTRL_BREAK`（Go 运行时映射到 SIGINT 路径）。
- 若环境没有控制台导致控制信号无法投递，脚本会回退为终止进程；此时 AOF 使用
  `--aof-fsync always`，每条写均已 fsync，重启核对仍然有效（脚本会如实报告停机方式）。

## 3. 关键实现位置

- `store/aof.go`：`AOFWriter` 生命周期（幂等 Close、后台 fsync WaitGroup）、绝对过期编码
  `EncodeSetCommand`/`EncodeExpireAtCommand`（`PXAT`/`PEXPIREAT`）、向后兼容的
  `LoadAOF` 回放（EX/PX/EXAT/PXAT、EXPIRE/PEXPIRE/EXPIREAT/PEXPIREAT/PERSIST）。
- `store/store.go`：`aof` 改为 `atomic.Pointer[AOFWriter]`；`Set`/`ExpireAt`/`Persist`
  统一记录绝对截止时刻；`RewriteAOF` 用 `LockAll` 屏障保证快照一致与交换无竞争、无丢失；
  `ClosePersistence`/`WaitRewrite` 支撑停机顺序。
- `store/unlocked.go`：事务路径 `SetUnlocked` 不再丢弃 TTL；新增 `ExpireAtUnlocked`/`PersistUnlocked`。
- `store/rdb.go`：RDB 临时文件 + fsync + 原子 rename；值编码先于帧写入，未知类型降级为字符串而非写坏文件；格式仍为 v1。
- `server/tcp.go`：`TCPServer.Shutdown`（关监听 → 等在途命令 tracker → 关连接 → 等 handler）、
  连接 WaitGroup、`dispatchCommand` 提取与在途计数；新增 `PTTL/EXPIREAT/PEXPIREAT/PERSIST/DEBUG SLEEP`
  与 `SET` 的 `PX/EXAT/PXAT` 修饰符。
- `server/http.go` + `server/http_expiry.go`：HTTP 写入支持与 TCP 一致的 TTL 参数
  （query 与 JSON envelope：`ttl/ex/seconds/ttl_ms/px/expires_at/exat/pxat`），
  新增 `GET /v1/kv/:key/ttl` 与 `POST /v1/kv/:key/expire`。
- `server/shutdown.go`：`GracefulShutdown` 并发排空两个入口，最后才 `ClosePersistence`。
- `cmd/server.go`：SIGINT/SIGTERM 后调用 `server.GracefulShutdown`（20s 预算），随后保存 RDB。
