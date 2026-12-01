# 阶段 3 第四增量证据（T-3-005：记忆召回接线面）

版本：V1.0（2026-12-01）

状态：生效。

范围：`T-3-005` 交付——`internal/harness/memrecall`，把 `ports.Cognition` 的召回一半接到 `memorygovernance` 治理端口；反思一半显式声明未接线。

依据：《项目规划方案》§13.3、§17.1；`docs/ops/stage3-t3-004-evidence.md`。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L1 | 首版：召回接线面与 fail-closed 语义取证 |
| R2 | 2026-12-01 | L1 | 收口：审计链适配器与场景声明读取接线，`AuthOptions.Cognition` 不再为 nil |
| R3 | 2026-12-01 | L1 | 召回端到端判据（写入 → 召回 → 真实审计链）+ G-03 增默认关断言 |

***

## 1 为什么接 `ports.Cognition` 而不是再改回合循环

底座回合循环里已经有唯一召回点 `turnLoop.recallMemory`（`turn.go` §P15.3）：它只看 `cognition.Injecting()` 与 `cognition.Recall(...)`，失败就记 `session/degraded` 后继续。也就是说**注入点早就存在**，缺的是实现。因此本增量在 `ports.Cognition` 这一侧补实现，`turn.go` / `hubsvc` 一行不改——不引入 F-03 补丁，也就不动 G-01 的逐文件重放判据。

## 2 语义

| 判据 | 实现 | 取证 |
| --- | --- | --- |
| 默认不召回 | `DefaultRecall=false` → `Injecting()=false`，`Recall` 直接返回空且**不落事件** | `TestUndelcaredRecallDoesNothing` |
| 声明后召回 | 经 `Port.Recall` 取 digest，落 `memory/recall` | `TestDeclaredRecallReturnsDigests` |
| 跨用户 | 空命中，不泄露 | `TestDeclaredRecallReturnsDigests` |
| fail-closed | 审计不可写时同时返回错误与空命中 | `TestRecallFailsClosedOnAuditError` |
| 反思不伪装 | `Settle` 返回 `ErrReflectNotConnected`，由回合循环记 `session/degraded` | `TestSettleIsExplicitlyNotConnected` |

## 3 收口：服务端装配（R2）

| 项 | 落点 | 判据 |
| --- | --- | --- |
| 审计链适配器 | `internal/harness/app/memory.go` 的 `memoryLink` | 把 `Record(audit.Record) error` 翻成 `AuditLog.Append(rec, nil)`；审计不可写时端口 fail-closed |
| 场景声明读取 | `memoryDeclared(repo, closureID)` | 读闭包 `settings_flat["settings.memory.default_recall"]`；缺闭包 / 坏 JSON / 类型不对一律按未声明（默认关） |
| 后端与端口 | `openMemory(...)` | `<data>/memory/entries.ndjson` + `memorygovernance.Port`（`WriterRole=hub`，`Inject=DurableRecall=声明值`） |
| 接线点 | `RunServer` 的 `AuthOptions.Cognition` | 由 `Memory.Cognition()` 提供，不再是 nil |

单测 `memory_test.go` 覆盖六种声明形态与"缺闭包即关"。

## 4 端到端判据（R3）

| 判据 | 落点 | 口径 |
| --- | --- | --- |
| 写入 → 召回 → 审计链 | `tools/gate/g12_extension` 的 `checkRecallEndToEnd` | 后端 `memorystore`、治理端口、审计 `hubsvc.OpenAudit`（`standard` 档）全部用**真件**，无替身：写入返摘要 → `memrecall` 召回摘要必须相等 → 审计链上必须出现 `memory/recall` 且该记录 `payload_digest` 非空、链未降级 |
| 默认关（进程级） | `tools/gate/g03_lifecycle` 6c | 样本闭包未声明召回时，两条真回合后 `<data>/memory/entries.ndjson` **不得存在**、审计里**不得**有 `memory/recall` |

一处口径纠偏：审计链只存载荷摘要、不存正文，因此"账本里能找到命中摘要"这句话不成立；成立的判决是
「召回返回的摘要 == 写入摘要」+「链上有 `memory/recall` 且载荷摘要非空」。原判据写错一次，已按事实改。

## 5 边界（仍未做，不宣称）

- 回合循环那一跳（`recallMemory` → `cognition.Recall`）由底座既有代码承担，本仓库未再增进程级断言：G-03 只证"关着"，正路靠上表的真件链路 + 底座自身门禁。
- **未做记忆写入入口**：回合里只有召回，没有"lesson 出口写记忆"（依赖反思，属阶段 4）。
- 反思（`Settle`）仍显式返回未接线。

## 6 边界（历史记录）

- **服务端尚未装配**：`app.RunServer` 的 `AuthOptions.Cognition` 仍为 nil，因此生产回合暂时不召回。接线还差两处：一是审计链适配器（治理端口要 `Record(audit.Record) error`，而 hubsvc 的审计封装是 `Append(rec, payload)`），二是场景声明读取（`settings.memory.default_recall` 的落点还没在场景包里定位）。
- 反思（`Settle`）属阶段 4 认知层，本卡不实现。

## 4 影响面

| 项 | 变化 |
| --- | --- |
| 新增包 | `internal/harness/memrecall`（含 5 例单测） |
| 门禁 | 无新增判据；`G-12c` 的 fail-closed 语义在此侧再证一次 |
| 版本 | 0.3.5 |
