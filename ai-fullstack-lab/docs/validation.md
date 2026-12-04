# 验证记录

日期：2026-11-08。环境：macOS arm64、Node 24.14.1、npm 11.11.0、Go 1.25.11、Python 3.9.6、Codex CLI 0.167.0。

## 已实际通过

| 检查 | 结果 |
|---|---|
| npm run check | 通过：契约一致、TypeScript、ESLint、Go race 测试、go vet、Next.js 生产构建 |
| npm run test:e2e | 2 条通过；真实浏览器 → Next rewrite → Go → 临时持久化文件 |
| Python 编排器测试 | 7 项通过：预览无副作用、串行成功、只读审查、门禁阻断、Agent blocked、并发锁、格式检查及超时终止 |
| npm run agent:plan | 通过；输出完整阶段，不调用模型、不写执行产物 |
| Skill Creator quick_validate.py | 3 个 Skill 均通过；校验器依赖安装在项目 .var/skill-check 虚拟环境 |
| YAML / TOML / JS 语法 | 通过；包括 OpenAPI、Compose、CI、自定义角色、Skill 元数据和脚本 |
| 契约漂移探针 | 故意修改生成类型时正确失败；确认检查不覆盖 Go 或 TS 源文件，探针恢复 |
| npm 安装审计 | 局部依赖覆盖后为 0 vulnerabilities；这是本次安装时的审计结果 |
| 进程清理 | E2E gracefulShutdown 结束后，确认测试 API / Next / 开发编排进程均已退出 |

Go 测试覆盖正常 CRUD、重新打开存储、非法字段、缺字段、非法状态、标题边界、存储失败不改内存、并发创建、超大请求、不支持的 Content-Type；HTTP 用例同时依据 OpenAPI 验证响应。

浏览器第一条用例调用真实后端，完成创建、doing、刷新、done、删除，并验证非法请求。第二条仅拦截请求返回 503，用于验证错误提示，未以 mock 代替真实联调用例。

## 验证中修正的问题

- 健康检查响应从内联枚举改为命名 Health Schema，避免生成器漏掉枚举类型。
- 移除生成器配置中的固定 output，让脚本明确控制目标，契约检查真正只生成到临时目录。
- 将请求格式错误统一映射到契约声明的 400 JSON 响应。
- 错误提示断言限定到任务工作区，避免匹配 Next.js 自带 route announcer。
- Playwright 退出时先发送 SIGTERM，使开发脚本有机会清理分离进程组。
- 修复开发工具间接依赖 minimatch 的已知问题；覆盖理由见架构文档。

## 未验证与使用边界

没有执行真实模型开发：编排器控制流程通过测试，CLI 参数已按本机帮助核对；模型认证、额度、生成质量与项目配置的信任状态需要运行 --execute 后验证。不会声称本次已完成 AI 开发整条模型链路。

没有 Docker 工具，镜像与 Compose 未执行构建或启动。未发布到任何环境。JSON 存储适合单进程本地示例，没有登录和多租户能力。

CI 文件位于用户要求的新子目录中；作为独立仓库根目录时生效。保留父仓库结构时需按实施文档接入父仓库的 workflow 目录。

Next.js dev 自动生成 apps/web/AGENTS.md 和更新 next-env.d.ts；保留框架生成的指导与类型入口。所有运行日志、数据与校验虚拟环境均被 Git 忽略。

## 2026-11-09 可靠性优化验证

本轮仅修改ai-fullstack-lab内部：客户端错误恢复与写入反馈、开发启动、存储快照校验、测试和文档。API契约和生成文件未变；依赖版本未升级，任务优先级实践保持未实现。

| 命令/检查 | 实际结果 |
|---|---|
| npm run check | 通过，保留原有全部检查并纳入脚本与编排器测试 |
| npm run test:tooling | 9项通过：端口配置、重复端口、占用后释放、健康恢复、错误健康内容、挂起超时、中断、子进程退出、CLI占用早失败 |
| npm run test:automation | 7项通过，使用隔离目录和阶段替身，无真实模型调用 |
| npm run test:api | race测试与go vet通过 |
| npm run test:e2e | 6条通过，包含原有生命周期与错误提示及4条新增可靠性场景 |
| Next生产构建 | 通过，类型检查与ESLint通过 |
| 契约生成一致性 | 通过，未修改API协议或手写生成物 |

新增后端测试先在旧实现中复现了6类非法快照被接受：缺ID、空白标题、超长标题、非法状态、缺时间与重复ID。修复后启动拒绝这些快照且保留原文件，同时验证合法旧任务和空快照兼容。创建、更新和删除均在临时文件写入之后人为制造rename失败，确认内存、原快照与临时文件清理符合预期。

浏览器新增场景：读取失败后直接重试真实列表；真实POST成功后即使列表GET被配置为失败也正确显示已保存任务；POST失败保留草稿并显示后端错误；挂起POST时锁定草稿，额外触发两次submit仍只产生一次真实写入。错误分支的请求拦截只用于触发失败，持久化断言使用真实Go API。

运行日志保存在.var/optimization-check.log与.var/optimization-e2e.log，均被Git忽略。Next构建/开发自动维护的类型入口按框架行为保留。没有执行真实模型、Docker、远端CI或生产部署；客户端防重复提交不是服务端幂等机制，端口探测也不是跨进程独占锁。

E2E退出后，通过重新探测确认3100/8181端口均已释放；文档本地链接与git diff --check通过。

## 2026-12-05 任务优先级迁移与并发写入收敛

本轮实现任务优先级 `low` / `normal` / `high`（默认 `normal`）。注意：`specs/examples/task-priority.md` 示例写的是 `low/medium/high` 默认 `medium`，本次任务书明确取值为 `low/normal/high` 且默认 `normal`，实现与验收以任务书和 `contracts/openapi.yaml` 为准。

| 命令/检查 | 实际结果 |
|---|---|
| `npm run contracts:check` | 通过：OpenAPI 与 `apps/api/internal/api/generated.go`（oapi-codegen v2.5.1）、`apps/web/src/lib/api.generated.d.ts`（openapi-typescript 7.13.0）字节级一致 |
| `npm run test:api`（`go test -race ./... && go vet ./...`） | 通过：tasks 包 20 个测试函数全部通过；新增 `priority_test.go` 11 个测试函数，覆盖旧数据迁移写回、非法优先级启动失败且原文件不变、创建默认/指定优先级、状态与优先级独立更新、HTTP 响应 OpenAPI 校验、非法输入 400、同任务不同字段 48 并发收敛（磁盘与内存逐字节一致）、落盘失败 500 且内存/磁盘回滚、rename 失败回滚与临时文件清理、重启后列表等于停机前最后成功响应 |
| `npm run typecheck -w apps/web` | 通过 |
| `npm run lint -w apps/web` | 通过（ESLint 9 + Next 配置，无告警输出） |
| `npm run build -w apps/web` | 通过：编译、TypeScript 检查、静态页面生成均成功 |
| `npm run test:tooling` | 9 项全部通过 |
| `npm run test:e2e`（手动编排服务） | 7 条全部通过（Chromium 1254，26.7s），含新增“创建选 high → 中文徽章“高” → 只改状态优先级不变 → 只改优先级状态不变 → 刷新保留 low/doing → API 枚举核对 → 删除”用例；原 6 条浏览器用例行为不变 |
| 真实 `api.exe` 冒烟（仓库外脚本与数据） | 通过：旧文件启动自动补齐 `priority:"normal"` 并原子写回；创建/单字段 PATCH/组合 PATCH 正确；非法枚举与空补丁 400；32 个真实 HTTP 并发补丁后磁盘与列表一致；强杀重启后 GET 列表与停机前最后一次成功响应 JSON 完全一致 |

实现要点：

- 契约：`Task.required` 增加 `priority`；新增 `TaskPriority` 枚举 `[low, normal, high]`；`CreateTask.priority` 可选；`UpdateTask` 移除 `status` 必填，`status`/`priority` 均可选并加 `minProperties: 1`，表达“至少改一个字段”。
- 存储：`Open` 先解析为 `[]json.RawMessage`，区分“缺少 priority 键”（补 `normal`、标记迁移）与“键存在但非法”（含空串、`null`、数字、错误枚举）；全部条目校验通过后才用既有原子 commit 把迁移结果写回，任何校验失败都在写入前返回，原文件字节不变。`CreateWithPriority` 与 `UpdatePatch` 在同一把写锁内复制快照、合并字段，并由同一次“临时文件 → sync → close → rename → 替换内存”提交落盘；落盘失败时 `s.items` 不被替换。保留 `Create(title)` 与 `Update(id, status)` 旧签名，既有调用与测试无需改动。
- 处理器：创建省略优先级时取 `normal`；PATCH 用生成的 `*TaskStatus` / `*TaskPriority` 指针区分“未提供”与“提供”，单字段更新互不覆盖；契约校验器拦截非法枚举/空体/多余字段返回 400，处理器内的防御性校验同样映射 400；存储错误统一经 `ResponseErrorHandlerFunc` 返回 500。
- 前端：创建表单增加优先级下拉；卡片增加中文优先级徽章（低/普通/高，带配色）与卡片优先级下拉；状态与优先级统一走 `patchTask`，成功后用响应体整体替换对应任务，不做本地字段拼接。
- 工具修复：`scripts/contracts.mjs` 在 Windows 下 `spawnSync` 无法直接执行 `node_modules/.bin/openapi-typescript` 无扩展名 shell 垫片（ENOENT）；win32 时改为用 `process.execPath` 运行 `node_modules/openapi-typescript/bin/cli.js`，Linux/macOS 分支与全部比对逻辑不变，因此本机 `npm run generate` / `contracts:check` 可直接运行。

环境限制与未覆盖项（不编造证据）：

- 本机 `python3` 指向 WindowsApps 的 Store 别名（`python3 --version` 退出码 49，不可用），`npm run test:automation` 经 `python3` 启动会失败；改用 `python -m unittest discover -s tests/automation` 运行：7 项中 6 项通过，`test_timeout_terminates_hung_process` 报错为 Windows 临时目录清理 `PermissionError [WinError 32/5]`。同一用例在干净基线 `f7f5fa2` 上复现同样错误，属于既有 Windows 子进程/临时目录清理问题，与本次改动无关；未修改该测试或其检查命令。
- 官方 `playwright.config.ts` 的 `webServer` 调用 `npm run dev`（`scripts/dev.mjs`），其在 Windows 直接 spawn 无 `.exe` 后缀的 API 构建产物会 ENOENT（既有问题）。本次浏览器验证改为手动启动 Go API（`127.0.0.1:8181`，独立 `DATA_FILE`）与 Next dev（`127.0.0.1:3100`，`API_ORIGIN` 指向 8181），并使用 git 忽略的 `.var/playwright-local.config.mjs`（无 webServer）跑同一 `tests/e2e` 目录；验证后已停止两个服务并确认端口释放。
- 本机无法访问 `proxy.golang.org`，已通过 `go env -w GOPROXY=https://goproxy.cn,direct`（写入本 attempt 的 Go 环境配置文件，不在仓库内）与复用本机模块/构建缓存完成构建；CI（ubuntu + 官方代理）不受此影响。
- 未执行 Docker 构建、GitHub Actions 远端流水线或生产部署；因上述 `python3` 别名问题未整条运行 `npm run check` 串联，但链中各环节（test:tooling、test:automation 除既有 Windows 超时用例外、contracts:check、typecheck、lint、test:api、build、test:e2e）均已单独实际执行并记录结果。
