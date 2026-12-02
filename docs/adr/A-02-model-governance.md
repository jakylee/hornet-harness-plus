# A-02 模型治理：槽位租约、审批绑定与预占—结算—退款

版本：V1.1（2026-12-01）

状态：accepted

签署：owner，2026-12-01。

范围：`modelgw` 的回合级槽位租约、`approval_ref` 绑定、reservation 状态机、`cost/meter` 结算、失败与回退处理、100 回合对账规程。不覆盖提供方适配细节与准入令牌桶实现。

依据：《项目规划方案》§6.5、§7.1、§8.1、§8.4、§14.2；D-11、D-14；F-02、F-03；G-04、G-05。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L2 | 首版：lease、审批绑定、reservation 状态机与对账规程 |
| R2 | 2026-12-01 | L2 | 补记（不改变决策）：`timeout_ms` 同时约束拨号与 TLS 握手；失败分类以 `WroteRequest` 是否成功回调为主判据 |

***

## 1 背景

底座 `providers` 直连 HTTP，`budgetapproval` 只裁决不预占，`basemin.Reserve` 是空实现，`quota` 只累计已落事实。结果是：调用前没有预算冻结，失败后无法证明是否扣款，崩溃后无法区分"已调用未结算"与"未调用"。本 ADR 把调用前、调用中、调用后三段固定下来，并把金额真值唯一收敛到 `cost/meter`。

## 2 决策

### 2.1 唯一调用入口

所有真实模型调用（含回退）必须经过 `GovernedProvider.Call`：

```
GovernedProvider.Call
  → 核验回合 lease 有效
  → 核验 approval_ref：budget/pre-call、动作、provider、模型、参数摘要、额度
  → 预占：写 reservation(reserved) 并 fsync
  → provider.Complete
  → 成功：按实际用量写 cost/meter → reservation(settled) 并 fsync
  → 失败 / 回退：refunded 或 carried，记录原因
```

禁止任何路径绕过 `GovernedProvider` 直连 `providers`；`llmprecall` 只复用其审批语义，不复用其调用顺序。

### 2.2 回合级槽位租约

* 槽位只在准入点获取（A-01 §2.3），不在调用前抢占。
* `lease` 字段：`turn_id`、`slot_id`、`expires`、`owner`（会话 / 租户）。
* `lease` 随 `ctx` 传入 `RunTurn` 与 `modelgw`；回退调用复用同一回合 lease。
* 结算完成后释放 lease；过期由准入层回收并落 `session/degraded`。
* 槽位满时准入拒绝，提供方调用计数必须为 0。

### 2.3 审批绑定

* `approval_ref` 只能来自 Server 审批端口对 `budget/pre-call` 请求签发的回执。
* 请求号稳定派生：`SHA256("hh|approval|" || intent_id || "|" || turn_id || "|" || call_index || "|" || provider || "|" || model || "|" || params_digest)` 的前 16 字节十六进制。
* 回执必须绑定：动作、provider、模型、参数摘要、额度、有效期。
* 更换 provider、模型、参数或调用序号必须重新审批、重新预占；不得复用上一次放行结果。
* 客户端不得自带任意 `approval_ref`。

### 2.4 reservation 状态机

状态：`reserved → settled | refunded | unknown`。

* 幂等键：`(intent_id, turn_id, provider, call_index)`。
* 每次转换幂等且可重放；转换前先写意图，转换后 `fsync`。
* `settled` 必须同时存在一条同 `turn_id`、同 provider、同 `call_index` 的 `cost/meter`。
* `refunded` 只在具备可验证的"未送达"证据时允许：请求在建立连接前失败、provider 明确回执未受理。
* 无法证明"未调用"或"已退款"的进入 `unknown`；`unknown` 禁止自动重试、禁止自动退款，直到对账或人工裁决。
* reservation 账本只承载控制状态（请求号、预占额、provider 幂等键、状态），不得作为计费依据，不得写第二套审计。
* 实现补记（2026-12-01）：`model.timeout_ms` 是单次调用总预算，同时用于独立 `http.Transport` 的拨号与 TLS 握手超时，不再继承 `http.DefaultTransport` 的 30s / 10s 隐藏上限；不得修改包级共享的 `DefaultTransport`。传输失败的 **未送达证据** 取 `httptrace.WroteRequest` 是否成功回调——未写出即不可能产生上游计费，可退款并允许有界回退；写出后的超时 / 重置进 `unknown`。错误类型与 errno 只用于细化 `reason`（超时按 `net.Error.Timeout()` 判定，兼容 Go 1.22 / 1.27 的错误形态差异），用户取消仍优先记为 `provider_canceled`。

### 2.5 金额真值

* 金额真值唯一：`cost/meter`（`meterwriter`，Server 单写）。
* 结算按实际用量写入 `cost/meter`，再转 `settled`；两者顺序不可交换。
* 计量失败不得声称结算成功；已写事实保留，reservation 保持 `reserved` 或转 `unknown`，按 A-05 的错误上抛处理。

### 2.6 失败与回退

| 情况 | 动作 |
| --- | --- |
| 提供方明确失败且未计费 | `refunded`，记录原因 |
| 传输层不确定失败、provider 支持同一幂等键 | 允许一次有界重试；仍不确定转 `unknown` |
| 提供方已调用、结算前进程崩溃 | 按 provider 幂等键 / 用量回执对账；无法证明转 `unknown` |
| 回退到另一 provider / 模型 | 重新核验 ref、重新预占，产生新的 `call_index` |
| 取消（派发前） | 不预占或释放预占；不写 `cost/meter` |
| 取消（派发后） | 按实际回执结算；无回执转 `unknown` |

### 2.7 对账规程（100 回合 DoD）

1. 审计侧：每个 `turn/intent` 必须有配对 `turn/result`（取消走 `turn_canceled`）。
2. 计费侧：每条 `settled` 指向同 `turn_id`、同 provider、同 `call_index` 的一条 `cost/meter`。
3. 调用侧：provider 调用计数 ≥ `settled + unknown`，且 ≤ `settled + unknown + 已确认未送达的 refunded`。
4. 正常路径 `unknown` 必须为 0；故障注入允许 `unknown > 0`，但必须证明未自动重试、未自动退款，并有对账或人工裁决记录。
5. 输出报告：三类计数、差异清单、复算命令。

## 3 备选与取舍

| 备选 | 结论 | 理由 |
| --- | --- | --- |
| 调用前才抢槽位 | 否 | 位置在 `BeginTurn` 之后，无槽位会形成"回合已开始却被拒"的未定义终态 |
| 只做配额不预占 | 否 | 崩溃后无法区分已调用与未调用，无法证明退款 |
| 新建计费账本作为第二真值 | 否 | 违反单一事实链；金额真值只能是 `cost/meter` |
| 失败一律自动退款 | 否 | 无法证明未送达时会重复退款；与 D-14 冲突 |
| 回退复用上一次审批 | 否 | 参数与调用序号变化后审批不再成立 |

## 4 后果

* 每次调用多一次 reservation `fsync`，回合延迟增加；换取崩溃后可判定。
* `unknown` 会成为需要人工裁决的显式状态；正常路径必须为 0。
* 回退路径成本上升（重新审批与预占），但可审计。
* 计量与预占顺序固定后，A-05 的备份必须同时覆盖 `cost/meter` 与 reservation 控制状态。

## 5 验证

| 门禁 / 测试 | 判据 |
| --- | --- |
| G-04 | 准入拒绝不进提供方；审批参数绑定；重放不重复结算；终态逐条命中 |
| G-05 | 每次调用与回退均有审批 / 预占 / 结算 / 退款；`unknown` 对账；槽位上限 |
| fake provider | 超时、限流、5xx、流中断、错误 usage 下的状态转换 |
| 崩溃注入 | 已调用未结算进入 `unknown`，不自动重试、不自动退款 |
| 对账 | 100 回合报告可复算，正常路径 `unknown=0` |

## 6 回滚

* 关闭 `modelgw` 治理等于关闭真实模型调用；不得退回直连 provider。
* reservation 与 `cost/meter` 均为 append-only；回滚实现不得删除已写事实。
* 若 `unknown` 无法裁决，保持隔离并交人工；不得自动"修复"。

## 7 关联

* 分叉：F-02、F-03。
* 决策：D-11、D-14。
* 门禁：G-04、G-05。
* 章节：《项目规划方案》§6.5、§7.1、§8.1、§8.4、§14.2。
* 其他 ADR：A-01（准入点）、A-05（Sync 与备份）、A-07（记忆与工具接线）。
