# 阶段 4 前置 · T-4-001 证据：P0 修复（结算崩溃恢复、取消计费、spill 转发）

版本：V1.0（2026-12-02）

状态：生效。

范围：`code-design-assessment-2026-12-01.md` 行动清单 A-1 / A-2 / A-3 / A-4 的落地与验收；不重新开放阶段 3 的出口判定。

依据：评估 §3（P0）、§6（修改顺序）、§9（行动清单）；D-18、D-19。

责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-02 | L1 | 首版：四项关闭，附测试名与口径 |

***

## 1 A-1 结算写盘失败与崩溃恢复（P0-1）

| 问题 | 处置 |
| --- | --- |
| 写盘失败被当成「没结算成功」→ 可退款 / 可重发 | 新增 `reservation.ErrStorage`，`appendLocked` 的 mkdir / open / write / fsync 全部带上它，与 `ErrConflict` 分开 |
| 结算写失败后进程继续接活 | `modelgw` 置毒（`poisoned`）：本进程后续调用一律拒绝，返回置毒原因；不退款、不重试 |
| 崩溃后残留 `reserved` 无人处置 | `Ledger.Reconcile`：有同摘要计量证据 → 按证据 `settle`；没有 → `unknown`（`restart_reconcile`）。**两条都不含重发调用** |
| 重启后 `call_index` 从 0 重数 | `Ledger.MaxCallIndex()` + `Governed.New` 用它播种；`modelgw.MeterDigest` 导出，使对账与写计量共用一份摘要口径 |
| `Reserve` 复用不校验内容 | `request_id` / 额度不一致即 `ErrConflict`；同内容仍幂等返回 |
| 启动对账无人调用 | `app/governance.go` 在计量 sink 打开后、`admission` 装配前执行 `ledger.Reconcile(meterEvidence(dataDir))`，失败即拒启 |

验收测试：

- `TestSettleStorageFailureIsTyped`（写盘失败带 `ErrStorage`，且不被判成状态冲突）
- `TestReserveReuseMustMatch`（复用时 `request_id` / 额度不一致即冲突）
- `TestReconcileNeverRedispatches`（有证据结算、无证据 unknown、重复对账不写盘）
- `TestMaxCallIndexSurvivesReopen`（重开库后索引接续）
- `TestRestartUsesLedgerCallIndex`（重启后 `call_index=1`，残骸不改判，计量恰一行）

## 2 A-2 `context.spill` 包装器破坏治理接口（P0-3）

- `wiring.SpillProvider` 新增 `ProvideTurnCtx`：内层实现 `turn.CtxContextual` 时**转发带 ctx 的调用**（不退回 `Provide`——`Governed.Provide` 一律拒绝，退回等于绕过治理）；阈值未开时逐字透传。
- 回填 `turn.Reply.Provider` 恒为内层标识，不出现 `+spill` 后缀，计量归因与 `cost/meter` 口径一致。

验收测试：`TestSpillProviderForwardsCtx`、`TestSpillProviderKeepsProviderIDOnSpill`。

## 3 A-4 取消与计费（P0-4，D-18）

口径：**已派发照计**。`provider_canceled` 分支走 `settleCanceled`：按预占额度写一条计量、账本转 `settled`、`Stats.Canceled++`，取消错误原样上抛。
验收测试：`TestCancelAfterDispatchIsBilled`（账本 `settled` 且 `amount=10`、计量恰一行、统计取消 1 / 未知 0 / 退款 0）。

## 4 A-3 契约（P1-0，D-19）

裁决为**不进 `Bind`**：`RequestID` 不参与核验比较，`Quota/UserID` 也不在本轮扩张；按「已知缺口 + 威胁模型接受」记录，不升 `hbs/10`。防重放仍由 `call_index` + 预占幂等键承担。

## 5 边界

- 置毒后没有自动恢复路径：进程需要重启并由启动对账收口。这在语义上是对的——账写不进去时，重启是唯一不会把账搞得更乱的动作。
- `Reconcile` 只按摘要连账，不解析正文；摘要口径由 `modelgw.MeterDigest` 单点定义。
- 本批不改 `turn.go` 的编排，也不动契约向量。
