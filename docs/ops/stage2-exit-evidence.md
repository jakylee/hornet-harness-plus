# 阶段 2 出口证据（生命周期、重连与耐久队列）

版本：V1.1（2026-12-01）

状态：accepted（owner 签署 2026-12-01）。

范围：对照《项目规划方案》§15 阶段 2 的九条出口条件，逐条给出可复跑证据与结论，并列出交付清单与遗留项。owner 已于 2026-12-01 签署出口，阶段 2 关闭；阶段 3 尚未开工。

依据：《项目规划方案》§5.5、§5.6、§6.7、§13.4、§14.2、§15；`docs/adr/`（A-04 实例锁、ADR-01 握手）；`docs/ops/lifecycle-and-locks.md`。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L1 | 首版：九条出口条件逐条取证，交付与遗留登记 |
| R2 | 2026-12-01 | L1 | owner 签署：九条通过，阶段 2 关闭，遗留项移交给阶段 3 及以后 |
| R3 | 2026-12-01 | L1 | 出口后补记：CI 由三门扩为四门并加 `gofmt` / `go vet`；签署判定与九条结论不变 |
| R4 | 2026-12-01 | L1 | 出口后补记二：`g03-lifecycle` 在 CI 侧一直为红（readiness 时序窗口），已修复；九条判定不变 |

***

## 一、交付清单

| 交付（§15 阶段 2） | 落点 | 状态 |
| --- | --- | --- |
| `init` / `run` / `status` | `cmd/hornetharness` | 完成 |
| 实例锁与实体校验 | `internal/harness/instancelock` | 完成 |
| 自检与设备清单原子保存 | `internal/harness/devicecheck` | 完成 |
| 信号、排空、退出码 | `cmd/hornetharness`（0/2/3/4）、`internal/harness/app` | 完成 |
| F-04 耐久队列全套 | `internal/harness/clientrt`、`nodeclient` 的 `Source` 分叉 | 完成 |
| 回合级取消与旧连接隔离 | `nodeclient` 迟到帧分账 | 完成 |
| F-10 `app_version` 与 `min_client_version` | `l2/wire/version.go`、`hubsvc/auth.go` | 完成 |
| 管理面只读 `status` | `internal/harness/health` | 完成 |
| liveness / readiness 分层 | `internal/harness/health`、`app.RunServer` 排空期降 readiness | 完成 |
| 安装器预建锁与 ACL（S-05） | `config.Init` 预建锁（0600 / 形态绑定）、`docs/ops/lifecycle-and-locks.md` | 完成（Windows DACL 遗留见 §四） |
| 证书轮换运维说明 | `docs/ops/lifecycle-and-locks.md` §5 | 完成 |
| G-03 门禁 | `tools/gate/g03_lifecycle`（registry `active`，CI 已接） | 完成 |

## 二、九条出口条件逐条判定

| 出口条件（§15） | 证据 | 结论 |
| --- | --- | --- |
| 同目录第二实例拒启 | `go run ./tools/gate/g03_lifecycle` 第 5 段：先起真进程并探活 `/healthz`，再在同一 `--workdir` 起第二个，得退出码 4 且 stderr 含「锁」 | 通过 |
| 锁文件删除或替换后拒启 | 同门禁第 8 段：占用期间删除在 Windows 被独占句柄拒绝（`ERROR_SHARING_VIOLATION`）、在 Unix 删除成功后 `Verify` 失败；释放并删除锁文件后再 `run` 得退出码 3 且提示「锁文件不存在」 | 通过 |
| 退出超时不出现「锁已释放但写线程仍在」 | 同门禁第 9 段：`RunServer` 返回后调用方持有的锁 `Verify` 仍通过，说明「停链路 → 关写链 → 返回 → 释放锁」顺序成立；`RunServer` 内部先 `BeginDrain()` 再 `stop()`、最后 `closeWrite()`，锁释放只发生在返回之后 | 通过 |
| 形态与工作目录布局冲突拒启 | 同门禁第 4 段：Server 目录按 Client 形态启动 → 退出码 3、提示「布局与启动形态不一致」；`config.Init` 对另一形态锁文件返回 `ErrModeMismatch` | 通过 |
| user / service 两种锁权限模型均通过 | 同门禁第 1 段：`init` 预建锁内容含 `mode`，Unix 下断言权限不宽于 0600；Windows 下以独占句柄（占用期不可删、不可二次打开）作为等价证据。两种模型都满足「非持有者无法写、二次实例无法进」 | 通过 |
| 断网重连不换 `run_id` | F-04：`run_id` 在 `clientrt` 一次性生成写入 `outbox/run.json`，重连路径只重建会话不换运行标识；G-02「F-04 持久队列常驻」断言同一队列跨多次运行 `run_id` 不变；`patches/F-04-durable-source` 回归用例覆盖重连分支 | 通过 |
| 进程重启后队列可恢复、Ack 原子、`intent_id` 单调递增不复用 | `clientrt` 用例：正文先落盘再写条目、恢复期按正文是否在盘上标 `body_missing` 且不可重放、`Ack` 先删盘后删内存、`Peek` 按盘上事实分类、满队列返回 `ErrQueueFull` 不淘汰；G-02 真跑「入队 pending=1 → 排空 pending=0 且 body_missing=0 → 断言正文已删盘」 | 通过 |
| 任何 `TypeError` 重连后不自动重放 | F-04 第三增量：收到 `error` 帧且在断连返错之前调 `Source.NoAutoReplay(pending)`，盘上条目标 `no_auto_replay` 并保留正文作证据，重连后该条目不进入发送集；`patches/F-04-durable-source` 回归用例锁定该行为 | 通过 |
| 取消不覆盖新回合 | 旧连接隔离分账：号不属于当前回合的 `result` 按「本连接是否发过该号」拆成 `ChainedFrames`（补尾）与 `StaleFrames`（迟到帧 / 他人回合），两类都不写当前回合；`Result` 增 `AckFailures` / `RejectMarkFailures` / `StaleFrames` 三类计数并累加 | 通过 |

## 三、门禁状态

| 门禁 | 状态 | 最近一次结果 |
| --- | --- | --- |
| G-00 docs | active | PASS（版本头、禁词、表格、ADR 登记、registry、代码引用） |
| G-01 contract | active | PASS（full 模式：未登记文件逐字一致、F 清单完整且 patch 可重放、向量零 diff、七面 A/B 逐例一致、差异清单三项） |
| G-02 slice | active | PASS（echo 回合、TLS echo、审计链 10 行、会话索引、回合账本、形态装配、启动顺序、CLI echo、Client 无监听、写链失败不监听、F-04 持久队列常驻、F-10 版本门槛） |
| G-03 lifecycle | active | PASS（init 预建锁与权限、`admin_listen` 回环、退出码 3/4、形态冲突拒启、跨进程排他、liveness/readiness 分层、只读 status、锁释放顺序、锁被删或被换拒启、优雅退出） |

`build/gate-registry.json`：active 4 / skeleton 0 / planned 11。CI（`.github/workflows/gates.yml`）已接入 G-00、G-01（`-mode=ci`）、G-03、全量 `go test` 与 `go build`。

补记（2026-12-01，出口后）：CI 已补 `g02-slice`、`gofmt`（只查非复制区）与 `go-vet` 三个作业，现在是四门加格式与静态检查。G-02 依赖的闭包样本 `dist/cl-82d6baa780985283/` 随仓库入库，Linux runner 无需上游挂载即可跑；签署时「三门」的表述在补记前是准确的，签署判定本身不变。

补记二（2026-12-01，出口后）：核对远程 CI 运行时发现 `g03-lifecycle` 从签署那次起一直为红——`/readyz` 拿到 503 `not_ready`。根因是 `app.RunServer` 先起管理面 listener、探测 80ms 后才 `SetReady(true)`，留下「`healthz` 已 200、`readyz` 仍 503」的窗口；本机与时序更慢的 runner 表现不同，所以本机九条取证全绿时没暴露。修复为「先置真再 listen」，G-03 的 readiness 断言保持单次不轮询。九条出口条件的本机证据与签署判定不受影响，但「G-03 已接 CI」在此之前只在定义上成立：接了却红着，不算接上。详见 `docs/ops/implementation-assessment-2026-12-01.md` §9.4。

## 四、遗留与移交

以下四项均不阻塞阶段 2 出口：前两项在九条出口条件之外，后两项的出口口径已由队列层用例与分叉回归用例覆盖，正式门禁归属阶段 3 与阶段 4。

| 项 | 说明 | 承接 |
| --- | --- | --- |
| Windows DACL 硬化 | `go.mod` 当前无 `golang.org/x/sys` 依赖，未用 `SetNamedSecurityInfo` 给锁文件加显式 DACL；现以「独占句柄 + 目录 0700 + 锁文件 0600」组合达成同等效果（非持有者无法打开，二次实例必然撞失败）。若要按服务账户做显式 ACL，需先引入依赖并补 S-05 的服务账户用例 | 阶段 3 安全项或 S-05 专项 |
| 管理面计数器 | `/status` 的 `sessions` / `turns` 已具备注入点（`SetCounters`），但当前装配未注入数据源（会话索引与回合账本尚未暴露计数接口），字段按 `omitempty` 缺省 | 阶段 3 起接会话索引与账本 |
| `TypeError` 门禁化 | 当前由 F-04 分叉回归用例覆盖，尚无独立门禁断言 | G-04（阶段 3） |
| 断网重连的进程级演练 | `run_id` 不换由队列层断言覆盖；「拔网线」式真网络演练依赖阶段 4 的重启与恢复场景 | G-07（阶段 4） |

## 五、复跑方式

```
go build ./...
go test -count=1 -timeout 300s ./internal/... ./cmd/... ./patches/...
go run ./tools/gate/g00_docs
go run ./tools/gate/g01_contract -mode=full
go run ./tools/gate/g02_slice
go run ./tools/gate/g03_lifecycle
```
