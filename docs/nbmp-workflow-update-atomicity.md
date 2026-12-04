# NBMP 工作流更新的事务边界与并发收敛

本文说明 `gateway-nbmp` 的 WDD（Workflow Description Document）更新接口如何把一次
“改写 Workflow + 多个 Task”的操作收敛为一个整体，以及如何在**没有 Kubernetes 集群**
的本地环境中验证这些保证。

相关代码：

- `internal/gateway-nbmp/svc/workflow_svc.go` —— HTTP 服务实现（Create / Update /
  Delete / Retrieve、公共标签）。
- `internal/gateway-nbmp/svc/workflow_update.go` —— 事务化更新：按工作流加锁、
  快照、差异计划、操作日志（journal）与补偿回滚、资源版本（ResourceVersion）
  乐观并发、删除中工作流保护。
- `internal/gateway-nbmp/svc/workflow_svc_test.go` —— 服务层整体性、幂等重试、
  并发、删除交错测试（基于 controller-runtime 的 fake client 与可注入故障的
  `scriptedClient`，无需集群）。
- `internal/gateway-nbmp/svc/workflow_http_test.go` —— 经真实 fiber 路由与中间件链
  的 HTTP 契约测试（路由、状态码、响应格式、失败后 GET 观察一致性）。

HTTP 路由、请求/响应格式、校验与默认值中间件
（`pkg/nbmp/http/v2/api_workflow.go`、`pkg/nbmp/svc/v2/*middleware*`）均未改动；
工作流 ID、`engine.nagare.media/workflow-*` 标签归属以及
`Task.Spec.WorkflowRef` 的从属关系保持原样。

## 语义保证

一次 `PATCH/PUT /v2/workflows/:id` 的结果只有两种：

1. **成功**：Workflow 根对象与其名下全部 Task 一起进入请求 WDD 描述的状态；
   响应体与随后的 `GET` 都返回新描述。
2. **未生效**：任何一步写入失败时，已执行的写入按操作日志逆序补偿，集群恢复到
   更新开始前的完整快照（Workflow 规格/标签/终结器 + 全部 Task 的名称、标签、
   `WorkflowRef`、`FunctionRef`、配置、端口）。调用方收到非 2xx 错误
   （普通故障经现有 `handleErr` 映射为 500；冲突类错误映射为 409），并且随后的
   `GET` 仍返回旧 WDD —— 调用方观察与集群实际状态一致。

用**同一份 WDD 重试**是幂等收敛的：更新前先把新 WDD 转换为目标资源集，再与
当前快照按 Task 名称做集合差异（新增 / 删除 / 更新）。失败回滚后重试会重新基于
恢复后的旧状态计算同一差异并成功；成功后再次重试，差异为空（仅按相同内容重写并
推进 ResourceVersion），不会累积孤儿 Task，也不会误删应保留的 Task。

### 并发

- 同一网关进程内，每个 Workflow ID 有一把互斥锁。更新临界区
  （读取快照 → 差异 → 全部写入 → Workflow 提交 → 回读）由该锁排他。
- 并发的第二个更新通过 `TryLock` 立即获得
  `409 Conflict`（`another workflow update is already in progress`），
  **不会**排队穿插，也不会静默成功；失败方不产生任何写入。
- 多网关副本 / 外部写者场景下，锁不跨进程；此时由 Kubernetes ResourceVersion
  提供乐观并发：每个写入都携带快照中的 RV，Workflow 根对象在最后一步以快照 RV
  提交。若期间有其他写入，提交返回 Conflict，已应用的 Task 变更全部回滚，调用方
  得到 409。因此最终集群状态一定整体对应某一个请求的完整描述，另一个请求得到
  明确冲突/失败。

### 删除交错

- `Delete` 与 `Update` 使用同一把 per-Workflow 锁，进程内临界区不重叠。
- 更新读取快照后检查 `metadata.deletionTimestamp`：工作流一旦进入删除流程
  （典型：存在 `engine.nagare.media/workflow-protection` finalizer 时执行
  DELETE，apiserver 置 `DeletionTimestamp` 但保留对象），更新直接返回
  `409 Conflict`，且不会清空 `DeletionTimestamp` 或改写规格，因此删除中的
  Workflow 不可能被更新“拉回可用”。
- Workflow 已被真正删除后，更新在 `Get` 处得到 NotFound，经现有错误映射返回
  404，不会重建 Workflow。
- 说明：网关 `Delete` 本身只删除 Workflow 对象（沿用原有行为）；Task 的回收由
  owner-reference 垃圾回收与 workflow-manager / task-shim 控制器完成，不在本次
  改动范围内。

## 运行测试（本地、无集群依赖）

测试使用 `sigs.k8s.io/controller-runtime/pkg/client/fake` 内存客户端与自定义
故障注入包装器，不需要 kubeconfig、envtest 二进制或任何外部服务：

```bash
# 仅运行 gateway-nbmp 全部测试（推荐，最快）
go test -vet=off -count=1 ./internal/gateway-nbmp/...

# 详细输出
go test -vet=off -count=1 -v ./internal/gateway-nbmp/svc/

# 只跑整体性 / 并发相关用例
go test -vet=off -count=1 -v ./internal/gateway-nbmp/svc/ \
  -run 'TestUpdate_FailureAtEveryPhase|TestUpdate_CommitConflict|TestUpdate_Concurrent|TestUpdate_RetrySameWDD|TestUpdate_Success|TestUpdate_Shrink|TestUpdate_RejectsWorkflow|TestDelete_|TestHTTP_'

# 竞态检测（Windows 上需要 gcc/cgo，本机 MinGW 可用）
go test -race -vet=off -count=1 ./internal/gateway-nbmp/svc/
```

测试清单：

| 测试 | 覆盖的保证 |
| --- | --- |
| `TestUpdate_SuccessConvergesToNewDescription` | 一次更新同时改写 Workflow 与 Task 集合；ID/标签/从属关系不变；响应与 GET 为新描述 |
| `TestUpdate_RetrySameWDD_IsConvergentAndIdempotent` | 同 WDD 连续重试 3 次，逻辑状态签名不变，不增删资源 |
| `TestUpdate_ShrinkToZeroTasksRemovesAll` | 新 WDD 不含 Task 时旧 Task 全部删除 |
| `TestUpdate_FailureAtEveryPhase_RestoresSnapshotAndRetryConverges` | 在“删旧 Task / 建新 Task / 更新保留 Task / 提交 Workflow”四个相位分别注入故障：断言返回 `*UpdateNotAppliedError`、集群逻辑状态签名与故障前快照 `reflect.DeepEqual`、`Retrieve` 仍返回旧 WDD；清除故障后用同一 WDD 重试成功并收敛到新集合，再次重试稳定 |
| `TestUpdate_CommitConflict_RollsBackAndMapsAsConflict` | Workflow 提交遇 RV Conflict 时回滚全部 Task，错误保持 `apierrors.IsConflict`（HTTP 409） |
| `TestUpdate_ConcurrentSameWorkflow_WinnerCommitsLoserGetsConflict` | 用通道钩子把请求 A 阻塞在快照读中持有锁，请求 B 确定性地得到 409；最终状态完整等于 A 的描述 |
| `TestUpdate_ConcurrentBurst_StateAlwaysMatchesOneCompleteDescription` | 16 个不同 WDD  goroutine 突发：至少一个成功、其余只能是 Conflict；最终 Task 集合与 Workflow 名称必须整体匹配某一个提交变体，杜绝半新半旧 |
| `TestUpdate_RejectsWorkflowAlreadyInDeletionFlow` | 带 finalizer + DeletionTimestamp 的工作流上更新返回 409，状态逐字段不变 |
| `TestDelete_ThenUpdate_ReturnsNotFoundAndDoesNotResurrect` | 删除后更新返回 404，不重建 Workflow |
| `TestDelete_OnFinalizerWorkflowEntersDeletionAndUpdateRejected` | 经真实 `Delete` 路径进入删除流程后，更新被 409 拒绝且 DeletionTimestamp/规格不被改写 |
| `TestHTTP_WorkflowCRUD_PreservesRoutesAndDocumentFormat` | POST 201+Location、GET/PATCH/PUT/DELETE 状态码与 WDD Content-Type、未知字段仍 400 |
| `TestHTTP_UpdateFailure_ErrorStatusAndGETStateStayConsistent` | HTTP 层注入提交故障：PATCH 返回 5xx，随后 GET 返回旧 Task 集与旧名称，集群签名一致；重试同 WDD 返回 200 且 GET 为新状态 |
| `TestHTTP_UpdateDeletingWorkflow_ReturnsConflict` | HTTP 层对删除中工作流返回 409、WDD 响应体为请求文档，GET 仍为旧 Task |
| `TestHTTP_UpdateCommitConflict_Returns409` | 提交冲突经 HTTP 错误映射为 409，GET 为旧状态 |

## 如何验证“失败后集群状态与调用方观察一致”

自动化测试中的等价验证链（`TestUpdate_FailureAtEveryPhase_*` 与
`TestHTTP_UpdateFailure_*`）：

1. 先用健康客户端/HTTP 建立旧状态 O（3 个 Task：`t-a/t-b/t-c`），并通过
   `collectCluster` 采集不含 RV/UID 的**逻辑状态签名**（Workflow 名称/描述/
   删除标记/finalizers；每个 Task 的名称、标签、`WorkflowRef`、`FunctionRef`、
   Config、端口）。
2. 用 `scriptedClient` 在指定写入相位注入确定性故障（钩子直接返回错误、不调用
   底层 fake）。
3. 断言更新返回 `UpdateNotAppliedError`（`errors.Is(err, ErrUpdateNotApplied)`，
   且 `RollbackErrs` 为空）。
4. 再次 `collectCluster` 并与故障前签名 `reflect.DeepEqual` —— 证明集群回到
   更新前完整状态。
5. 调用 `svc.Retrieve`（即 HTTP `GET /v2/workflows/:id` 的服务端实现）并提取
   WDD 中的 Task ID —— 断言调用方观察到的仍是旧集合 `[t-a t-b t-c]` 与旧名称。
   第 4、5 步一致，即“集群实际状态 == 调用方观察”。
6. 移除故障后用**同一份**新 WDD 重试，断言成功且集群/GET 均为新集合
   `[t-a t-c t-d]`（`t-b` 被删、`t-d` 被建、`t-a/t-c` 配置更新），再重试一次
   签名不变 —— 证明重试收敛、无累积/误删。

在真实集群（或 kind/envtest）上的手工核对步骤（故障注入可借助代理/拦截或在
测试中使用 `scriptedClient`；以下为不注入故障时的常规核对）：

```bash
# 1. 创建旧 WDD
curl -sS -X POST "$GW/v2/workflows" -H 'Content-Type: application/mpeg-nbmp-wdd+json' \
  -H 'Accept: application/mpeg-nbmp-wdd+json' -d @old.wdd -i

# 2. 观察集群侧真实资源（标签是网关写入的归属标签）
kubectl -n "$NS" get workflows,Tasks \
  -l engine.nagare.media/workflow-name=<workflow-id> -o wide

# 3. 更新过程中若某一步失败，接口返回非 2xx；此时立即对比：
curl -sS "$GW/v2/workflows/<workflow-id>" \
  -H 'Accept: application/mpeg-nbmp-wdd+json' | jq '.processing."connection-map"'
kubectl -n "$NS" get tasks -l engine.nagare.media/workflow-name=<workflow-id> -o name
# 两者的 Task 集合应与更新前完全一致。

# 4. 用同一份 WDD 重试，直到返回 200；重复重试后 Task 列表应稳定：
for i in 1 2 3; do
  curl -sS -X PATCH "$GW/v2/workflows/<workflow-id>" \
    -H 'Content-Type: application/mpeg-nbmp-wdd+json' \
    -H 'Accept: application/mpeg-nbmp-wdd+json' -d @new.wdd -o /dev/null -w '%{http_code}\n'
  kubectl -n "$NS" get tasks -l engine.nagare.media/workflow-name=<workflow-id> --no-headers | wc -l
done
```

并发核对可同时发起两个不同 WDD 的 PATCH：

```bash
curl -sS -X PATCH "$GW/v2/workflows/<id>" -d @a.wdd ... &
curl -sS -X PATCH "$GW/v2/workflows/<id>" -d @b.wdd ... &
wait
# 期望：一个 200，另一个 409（或经 RV 冲突的 409/5xx 后自动回滚）；
# 最终 kubectl get tasks 的集合与 Workflow spec 名称整体等于 A 或 B 之一，
# 不允许出现 A、B 任务混杂。
```
