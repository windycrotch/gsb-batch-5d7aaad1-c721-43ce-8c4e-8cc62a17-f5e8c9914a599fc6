# 会话独立关闭与重连隔离

服务端 `Listen` 的接入与关闭链路改造，解决两类线上问题：批量断开时关闭流程互相拖累、个别会话卡住并影响新连接接入；重连后旧连接迟到数据串到新会话。

## 接入链路解耦

- `listener.serve` 在独立 goroutine 中持有原始 `net.Listener`，每个 `Accept` 到的连接交给独立握手 goroutine；一个握手卡住（包括对端在建连中途静默）不会阻塞后续 Accept，也不会拖住其他会话的关闭。
- 握手结果经带缓冲通道交给 `AcceptEnd`；监听器关闭时未被消费的就绪 End 会就地关闭，不泄漏 goroutine 与定时器。
- 监听器持有自己的 ClientID 工厂（`id.Inc`）与 `sessionRegistry`，不再共享进程级全局计数器；不同监听器之间不可能发出相同 ID。

## 会话关闭彼此独立、有界返回

- `ServerEnd.Close` 由 `sync.Once` 保护：重复调用共享同一次关闭，不会重复发送 DisConn（连接层 `closeOnce` 再兜底一次线包幂等），也不会让已结束会话再次触发下线回调。
- 优雅关闭仍先排空已排队消息，再走既有四层握手；应用层 stream 的 drain 逻辑保持不变。
- `CloseTimeout`（默认 `DefaultCloseTimeout`，可经 `EndOptions.SetCloseTimeout` 调整，负值关闭看门狗）到期后看门狗升级为 `ForceClose`：
  - `application.End.ForceClose` 改用独立的 `forceOnce`，即使优雅 Close 已持有 `onceClose` 仍能真正执行强制回收；
  - 新增 `dialogueMgr.AbortClose`，中断被不可达对端卡住的 `Close` 等待，资源仍由既有的 `readPkt -> fini` 路径回收；
  - `dialogue.Close/CloseWait` 同时监听 `ctx.Done()`，本地取消时不再干等 30 秒 shub 超时。
- 每个会话的关闭只操作自身的 conn/multiplexer/timer，互不共享锁，因此一批会话同时关闭时监听器仍可持续接受并完成新连接握手。

## 重连隔离

- `sessionRegistry` 记录本监听器全部存活会话的 ClientID：自动分配的 ID 先登记再返回；客户端自带固定 ID（`ClientIDAcquire=false`）经 `conn.OptionServerConnClaimFunc` 校验，与存活会话冲突时握手返回错误 ConnAck 并拆除新连接（`rejectHandshake` 带 2 秒兜底强制关闭），存活会话不受影响。
- 注册表条目只在该连接自己的下线回调（`listenerDelegate.ConnOffline`，`offlineOnce` 保证一次）中释放；旧连接的关闭流程不可能释放新会话的条目。
- 数据路径天然按连接隔离：旧连接的迟到数据包只进入旧 conn -> 旧 multiplexer -> 旧 End，新会话有独立的连接与路由，无法收到旧连接数据，也不会被旧连接关闭带走。

## 握手失败的有界回收

连接层三处握手失败（取 ID 失败、固定 ID 冲突、ConnOnline 失败）统一走 `rejectHandshake`：先按有序输出路径发送错误 ConnAck，再由 2 秒定时器兜底 `ForceClose`，避免对端不读 ACK 时握手 goroutine 与连接资源永久驻留。

## 测试

新增 `server` 包外部测试（`server_close_test.go`、`server_close_helpers_test.go`），全部可本地 `go test ./server/...` 运行：

- `TestServerCloseGraceful`：正常关闭，20 条排队消息全部送达后握手完成。
- `TestServerCloseIdempotent`：16 路并发重复 Close 全部返回，客户端只看到一次有序断开。
- `TestServerClosePeerUnreachable`：黑洞连接后 Close 在看门狗超时（约 2s）内有界返回。
- `TestServerCloseStormDoesNotBlockAccept`：50 个会话（半数黑洞）并发关闭期间，10 个全新连接仍能完成握手。
- `TestServerReconnectIsolation`：重连 ClientID 唯一；旧连接迟到数据只到旧会话；旧连接关闭后新会话仍可收发；第三次接入 ID 仍唯一。
- `TestServerRejectsConflictingFixedClientID`：固定 ID 冲突被握手拒绝，空闲 ID 正常通过，原会话不受影响。
- `TestServerOfflineCallbackOnceAndResourceReclaim`：重复关闭下下线回调恰好每会话一次，goroutine 数收敛、无泄漏。

验证命令：

```sh
go test -race ./server/... ./conn/... ./multiplexer/... ./application/... -count=1
go test ./test/e2e/... ./test/unit/... ./test/integration/... ./test/regression/... -count=1
go test ./test/chaos/... -count=1
go vet ./...
```

未新增线包类型、未改变线格式；直接调用 `NewEndWithConn`（不经 `Listen`）的路径不注入注册表与看门狗选项，保持历史行为。
