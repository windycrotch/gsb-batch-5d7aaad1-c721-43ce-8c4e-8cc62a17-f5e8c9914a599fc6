# 密码代际轮换 —— 验证报告

本目录的 `verify_migration.py` 与仓库根目录的 `rotation_test.go` 共同构成对
“媒体直链鉴权令牌的代际轮换与重启恢复”需求（验收项 A1–A8、风险 H1–H3）的
可复现验证。所有验证均在 Windows + Go 1.27 本地完成，不连接 Telegram。

## 复现命令

```bash
# 1) Go 验收测试：真实 net/http（httptest 真实 TCP 回环）+ 真实 Bot 命令分发
go test -count=1 -v ./...

# 2) 并发一致性：竞态检测器（A7/H1/I1）
go test -race -count=1 ./...

# 3) 真实编译二进制 + 真实子进程 + 真实 HTTP + 真实进程重启（A1/A2/A3/A5/A8）
python -X utf8 scripts/verify_migration.py

# 4) 手工观察
go build -o tgfilebot .
./tgfilebot -files ./files -rotate-password newsecret -grace 30s
./tgfilebot -files ./files -http-only
curl -i "http://127.0.0.1:8080/authcheck?hash=<旧密码签发的v2令牌>"
```

> 构建依赖说明：`go.mod` 通过 `replace ... => ../gogramN` 使用带上下文感知
> 下载/TCP 补丁的定制 gogram。评估工作区中该目录已就位（上游
> `github.com/xAmarnath/gogram@v1.8.0-beta.15` 源码 + 本地
> `telegram/compat_context.go` 兼容层，补齐基线代码调用的 `*Context` 系列
> API 与 `ErrWorkerTCPDead`、`DownloadOptions` 扩展字段）。该兼容层只影响
> 本地编译，不在本仓库 diff 内；生产鉴权逻辑不依赖任何 gogram 行为。

## 验收矩阵

| 验收 | 行为 | Go 测试（rotation_test.go） | 真实二进制 E2E（verify_migration.py） |
|---|---|---|---|
| A1 | 改密后旧 v2 / 旧六位 hash / 旧 key 宽限内通过，响应标记 `previous`/`migrated` | `TestMigr_A1_...` | 场景 B（含 `/stream` 响应头、落盘字段、根 `/` 状态） |
| A2 | 宽限结束旧代令牌拒绝，新代仍可用；边界时刻精确 | `TestMigr_A2_VerifyAuthGraceBoundaryClock`、`TestMigr_A2_HTTPGraceExpiryRealTime` | 场景 C（2s 宽限，真实等待 + 新进程加载已过期状态） |
| A3 | `disableLegacyHash=true` 时六位 hash 一律 401，v2/key 正常；支持运行时热切换 | `TestMigr_A3_DisableLegacyHashSwitch`（开→关→开） | 场景 D |
| A4 | 连续两次改密，第一代全部凭据失效，仅当代+上一代可用，落盘不含第一代密码 | `TestMigr_A4_DoubleRotationDropsFirstGeneration` | 由 Go 测试覆盖（两代保留语义） |
| A5 | 落盘轮换状态；重启后剩余时间按绝对时间戳续算，不重置/延长；过期后重启不复活 | `TestMigr_A5_RestartGraceUsesRealElapsedTime`、`TestMigr_A5_RestartAfterGraceExpiryDenies`（`newInfos` 重新加载） | 场景 B 真实杀进程→换端口→重启，断言剩余秒与 `passwordRotatedAt` 绝对时间表 ±2s 且小于重启前观测 |
| A6 | 落盘失败时 `RotatePassword` 返回错误，内存密码/代际/索引与磁盘均保持轮换前，新密码不被接受；恢复路径后可正常轮换 | `TestMigr_A6_SaveFailureKeepsMemoryPreRotation`（注入不可写 FilesPath） | 故障注入在 Go 层更精确，故由 Go 测试覆盖 |
| A7 | 32 读者 ×150 次并发鉴权与轮换同时发生，旧凭据 0 次被拒、0 数据竞争 | `TestMigr_A7_ConcurrentRotationAndAuthNoGap` + `go test -race`（0 DATA RACE） | — |
| A8 | 未改密时 key/v2/六位 hash 行为与改造前一致；无密码时放行 | `TestMigr_A8_BaselineAuthUnchanged` | 场景 A（真实二进制） |
| 命令入口 | 真实 `dispatchBotCommand` 驱动 `/password`（含空格密码、尾随宽限）、`/grace`、非管理员拒绝、显式 `0` 立即失效 | `TestMigr_BotCommand_PasswordAndGraceDispatch`、`TestMigr_Command_PasswordExplicitZeroGrace` | E2E 通过 `-rotate-password` CLI 走同一 `RotatePassword` 落盘路径；场景 E 验证显式 `0` 覆盖 600s 配置默认 |

## 最近一次结果

- `go test -count=1 ./...`：14/14 通过。
- `go test -race -count=1 ./...`：`ok tgfilebot`，0 个 DATA RACE。
- `python -X utf8 scripts/verify_migration.py`：退出码 0，**119 项检查全部通过**
  （场景 A 基线、B 轮换宽限+真实进程重启续算并覆盖 `/stream` 与 `/link` 入口、
  C 宽限过期、D 开关禁用短 hash、E 显式 0 覆盖配置默认；断言覆盖真实 HTTP
  状态码、响应头与 JSON 字段）。
- `go vet ./...` 与 `gofmt -l .` 均干净。

## 关键实现位置

- `rotation.go`（新增）：`AuthResult`/`HashEntry`、纯决策 `verifyAuth`
  （时钟可注入）、`previousGraceState`（绝对时间）、`RotatePassword`、
  宽限解析、迁移响应头、`/authcheck` 处理器、根状态结构。
- `auth.go`：代际感知的 hash 索引重建（当代+唯一上一代，确定性碰撞策略）、
  `authenticate`/`lookupHash`、兼容入口 `checkPass`。
- `config.go`：`Conf` 新增宽限配置与轮换持久化字段；复用
  `refreshConf` 的“先原子落盘、后发布快照”顺序。
- `http.go`：`handleParams(w, r)` 统一鉴权并写迁移头；新增 `/authcheck`
  路由；根 `/` 暴露 `密码轮换` 状态；7 个受保护入口全部接入。
- `command.go`：`/password` 轮换编排（含可选宽限、状态回复、失败不改变状态）、
  新增 `/grace`、`/check` 显示代际与剩余宽限。
- `main.go`：`HashIndex` 类型、`Params.Auth`、`-http-only` 与
  `-rotate-password/-grace` 验证/运维模式（默认行为不变）。
