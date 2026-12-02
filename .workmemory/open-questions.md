# 未决问题与阶段出口

版本：V1.7（2026-12-02）

状态：生效。

范围：跨 Agent 的未决事项、决策状态与阶段出口记录；只记状态与指针，结论以《项目规划方案》§19 与 `decisions.md` 为准。

变更记录：

| # | 日期 | 摘要 |
| --- | --- | --- |
| R1 | 2026-12-01 | 首版：记录 D-06 / D-08 / D-16 与阶段 0 签署项 |
| R2 | 2026-12-01 | 阶段 1 / 阶段 2 出口签署后同步状态，关闭过期 pending 行 |
| R3 | 2026-12-01 | 阶段 3 第一增量收口：G-04 / G-05 置 `active`，阶段 3 状态改「进行中」 |
| R4 | 2026-12-01 | 阶段 3 出口评审通过：G-12a/b/c 置 `active`；阶段 3 改「评审通过（owner 签署待补）」，门禁账本同步为 9/15 |
| R5 | 2026-12-01 | owner 签署阶段 3 出口（评审 V1.1 accepted）；阶段 3 改 `signed` 并关闭 |
| R6 | 2026-12-02 | 代码设计评估 V1.1 行动清单入账：新增 `T-4-000`（阶段 4 前置）；P0-4 取消/计费口径待 owner 裁决 |
| R7 | 2026-12-02 | `T-4-000` 关闭：A-1～A-7 已收口；D-18 已派发照计、D-19 接受 P1-0 缺口；阶段 4 可开工 |

***

## 1 未决事项

阶段 3 已签署；阶段 4 前置已收口（`T-4-000 done`），阶段 4 可开工。`D-18` 已裁决“已派发照计”，`D-19` 将 `Quota/UserID` 未绑定列为已知缺口接受；G-01 `full` 与真实模型 100 回合仍是发布前检查。后续决策从 D-20 起。

| 编号 | 问题 | 结论 |
| --- | --- | --- |
| D-06 | 平台优先级 | Windows Server 优先，随后 Linux Server + Windows/Linux Client |
| D-08 | 浏览器写面、插件运行时、长期记忆编排 | 拓展层实现；复用底座插件包与 `memory*`，不引入第二套协议 / 身份 / 存储 |
| D-16 | 复制代码命名 | 保留上游命名；G-01 逐字比对，不要求 rename-map |
| D-18 / D-19 | 取消计费 / 审批回执绑定 | 已派发照计；`Quota/UserID` 不入 `Bind`，不升 `hbs/10`，按已知缺口接受 |
| T-4-000 | 阶段 4 前置：代码设计评估 P0/P1 收口 | done；残余边界见 `.workmemory/tasks/T-4-000.md` |

## 2 决策与门禁状态

| 项 | 状态 | 说明 |
| --- | --- | --- |
| D-01～D-16 | closed | owner 2026-12-01 裁决；D-04 按三项重估签署（阶段 3 19–25、总计 50–70 工程日） |
| G-00 docs | active | 本地与 CI 均跑；`tools/gate/g00_docs` |
| G-01 contract | active | 逐字比对、patch 前向重放、向量零 diff、七面 A/B；CI 跑 `-mode=ci` |
| G-02 slice | active | 本地与 CI 均跑；`tools/gate/g02_slice` |
| G-03 lifecycle | active | 本地与 CI 均跑；`tools/gate/g03_lifecycle` |
| G-04 turn | active | 本地与 CI 均跑；准入拒绝、回执绑定、重放不重复结算、失败退款 |
| G-05 model | active | 本地与 CI 均跑；回退审批、`unknown` 对账、槽位上限 |
| G-12 extension | active | 含 a/b/c 三个子判据；本地与 CI 均跑（2026-12-01 补 `g12-extension` 作业） |
| G-06～G-11 | planned | 阶段 4–5 逐项落地；registry 见 `build/gate-registry.json` |
| 阶段 4 前置 | done | `T-4-000`：P0-1/P0-3/P1-0/P0-4 与门禁纪律收口；残余边界见任务卡 |
| 阶段 4 正式 | 待开工 | G-06 / G-07 / G-11；任务卡 `T-4-007`～`T-4-009` 已建 |

## 3 阶段出口记录

| 阶段 | 状态 | 说明 |
| --- | --- | --- |
| 阶段 0 | signed | 2026-12-01；评审 `docs/ops/stage0-exit-review.md`，闭包规模 `docs/ops/stage0-closure-report.md` |
| 阶段 1 | signed | 证据 `docs/ops/stage1-exit-evidence.md` V1.3；九条全部通过 |
| 阶段 2 | signed | 证据 `docs/ops/stage2-exit-evidence.md` V1.1；owner 2026-12-01 签署，阶段关闭 |
| 阶段 3 | signed | 2026-12-01 owner 签署；`docs/ops/stage3-exit-review.md` V1.1 accepted；`T-3-001`～`T-3-011` 收口；遗留见评审 §3 |
