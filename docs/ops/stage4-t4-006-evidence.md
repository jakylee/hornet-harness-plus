# 阶段 4 前置 · T-4-006 证据：插件账本归因进审计链

版本：V1.0（2026-12-02）

状态：生效。

范围：评估 P1-1 的账本一项（`pluginledger` 复制就位但未接），T-4-005 遗留。

依据：`stage4-t4-005-evidence.md` §5；`code-design-assessment-2026-12-01.md` §4 P1-1；规划 §17（扩展不落审计是反模式）、P6.4 出口核对表。

责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-02 | L1 | 首版：装载/卸载事实进审计链、G-12a 增归因与底座演练断言、双轨口径说明 |

***

## 1 先看清底座账本的形状

`pluginledger` 只导出两个入口：`Run(plugins []pluginlifecycle.Plugin)`（演练一次装载→卸载并落两条审计事实）和 `UnloadOnly(ids)`。**没有**“装载一条落一行”的接口。

这不是缺功能，是职责划分：它管的是“状态能否严格回到装载前”的演练与归因，不是运行期逐次写台账。运行期每次装载落一行的那本账，`pluginhost` 的 `pluginledger.ndjson` 已经在做。

所以“把生产账本换成立底座 `pluginledger`”这个说法本身就要修正——正确的对齐是**按底座的设计拆分职责**：

| 事实 | 落哪里 | 谁判定 |
| --- | --- | --- |
| 装了哪个 / 什么版本 / 什么时候 | 审计链 `audit.ndjson`（`plugin/loaded`、`plugin/unloaded`） | `audit` 包（类型、`PayloadDigest` 口径） |
| 卸载后状态是否回到装载前 | 门禁演练 | `pluginlifecycle.Run` + `pluginledger.Run` |
| 运行形态可离线复算的逐行链 | `pluginledger.ndjson` | `pluginhost` 自建链（保留） |

## 2 生产：插件事实进审计链

`pluginhost.Options` 增 `Audit` / `Session` / `SceneRef` / `UserID`；`Auditor` 是 `Append(audit.Record, any)` 的最小接口，`hubsvc.AuditLog` 直接满足，不需要改切片。

顺序是「先落审计、再确认装载」：

```
p.Load → landPlugin(plugin/loaded) → loaded[id] = p → 账本 append
```

审计写失败时 `p.Unload` 撤回并返回 `PLUGIN_LEDGER_DEGRADED`——审计链写不下去就不算装上过。反过来（先记 loaded 再落审计）会留下“状态已变、链上无记录”的窗口，正是 §17 的反模式。

payload 用与底座 `pluginledger.land` 相同的键形：`{"plugins": [id]}`，摘要由 `audit.PayloadDigest` 算。这样门禁复算时不必知道实现细节，只按同一口径就能对上。

装配点 `app.openPlugins` 传 `Audit: audit, Session: "server-boot", SceneRef: sceneRef, UserID: "server"`。

**可观测的行为变化**：`g02_slice` 的审计链从 11 行变成 13 行——启动装载两个插件各落一条 `plugin/loaded`。g02 的判据是事件存在性断言、行数只打印，因此不需要改；但这个数字变化是接线生效的证据。

## 3 门禁：两类新断言

`G-12a` 在原有“清单/签名/顺序/账本链/禁运行期加入”之外加两段：

**（一）审计链归因**

- `plugin/loaded` 恰好两条、`plugin/unloaded` 恰好一条；
- 装载顺序 b→a，两条记录的 `PayloadDigest` 分别等于 `PayloadDigest({"plugins":["probe.b"]})` 与 `{"plugins":["probe.a"]}`；
- `plugin/unloaded` 不早于最后一次 `plugin/loaded`；
- 整链过 `audit.Verify`（`prev_hash` 相接）。

**（二）底座账本演练交叉**

临时装配一条完整底座链：`factlayers.NewRuntime` → `OpenWriter` → `factsink.OpenEvents().DurableSink()` → `groupcommit.NewCommitter(density=0)` → `factsink.OpenAudit().Sink()` → `audit.NewWithDensity(0)` → `groupcommit.NewLander` → `pluginledger.New`，然后 `Run` 两个插件（其中一个带副作用），断言：

- `Code == OK` 且 `Lifecycle.Restored`（卸载后严格回到装载前）；
- `AuditRecords == 2`（装载、卸载各一条）；
- `pluginlifecycle.VerifyOrder(Operations)` 为真（严格 LIFO）。

这段是四包里账本一项的真实使用点，也是唯一一次把 `factlayers` / `groupcommit` / `factsink` / `audit` 串起来跑的路径——此前全仓没有 `NewCommitter` 的任何调用。

## 4 为什么不删 ndjson 链

`pluginledger.ndjson` 仍有独立价值：单文件、逐行、`prev` 串链、可离线复算，运维拿一个文件就能核“这台机器装过什么、顺序对不对”，不需要解析审计链的 payload 摘要。审计链记的是归因事实（谁、何时、改变了什么能力面），两者的读者和用途不同。

风险是“两本账各说各话”。因此门禁把两者放在同一次装载动作后交叉核对：ndjson 账本 3 行（load b、load a、unload a），审计链 loaded 2 + unloaded 1，顺序一致，摘要同口径。哪一天有人只改一边，G-12a 会红。

## 5 边界

- 账本降级（审计链写失败）时插件会被撤回，但**运行形态账本**里可能已经留下前一行。这是既有 `ledger.append` 的语义，未在本轮改变：账本写失败返回 `PLUGIN_LEDGER_DEGRADED`，状态已改不回退，只在返回错误里体现。要彻底消灭这个窗口需要两阶段提交，属阶段 4 恢复门禁（G-07）的对账范围。
- `pluginledger.Run` 的 `UnloadOnly` 生产路径未接：跨进程卸载（上一会话装载、本会话卸载）需要装配方按上一会话记录核对，当前部署未出现该形态。
- `factlayers` / `groupcommit` 只在门禁里装配，生产运行事实流仍是各模块自建账本（turns / meters / reservations）。把它们统一到一条运行事实链是阶段 4 之后的工程，不在 T-4-006。

## 6 复跑结论

| 检查 | 结果 |
| --- | --- |
| `go test ./...` | 全绿 |
| `g00_docs` / `g01_contract -mode=ci` / `g02_slice` / `g03_lifecycle` / `g04_turn` / `g05_model` / `g12_extension` | 全部 PASS |
| `g02_slice` 审计链行数 | 11 → 13（两个插件装载各一条 `plugin/loaded`） |
| `g12_extension` G-12a | 新增审计归因与底座账本演练断言均通过 |
