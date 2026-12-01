# 未决问题与阶段出口

版本：V1.3（2026-12-01）

状态：生效。

范围：跨 Agent 的未决事项、决策状态与阶段出口记录；只记状态与指针，结论以《项目规划方案》§19 与 `decisions.md` 为准。

变更记录：

| # | 日期 | 摘要 |
| --- | --- | --- |
| R1 | 2026-12-01 | 首版：记录 D-06 / D-08 / D-16 与阶段 0 签署项 |
| R2 | 2026-12-01 | 阶段 1 / 阶段 2 出口签署后同步状态，关闭过期 pending 行 |
| R3 | 2026-12-01 | 阶段 3 第一增量收口：G-04 / G-05 置 `active`，阶段 3 状态改「进行中」 |

***

## 1 未决事项

当前无阻塞阶段 3 的未决项。D-01～D-16 已由 owner 裁决关闭，结论见 `decisions.md` 与规划 §19；后续决策从 D-17 起。

| 编号 | 问题 | 结论 |
| --- | --- | --- |
| D-06 | 平台优先级 | Windows Server 优先，随后 Linux Server + Windows/Linux Client |
| D-08 | 浏览器写面、插件运行时、长期记忆编排 | 拓展层实现；复用底座插件包与 `memory*`，不引入第二套协议 / 身份 / 存储 |
| D-16 | 复制代码命名 | 保留上游命名；G-01 逐字比对，不要求 rename-map |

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
| G-06～G-12 | planned | 阶段 3 起逐项落地；registry 见 `build/gate-registry.json` |

## 3 阶段出口记录

| 阶段 | 状态 | 说明 |
| --- | --- | --- |
| 阶段 0 | signed | 2026-12-01；评审 `docs/ops/stage0-exit-review.md`，闭包规模 `docs/ops/stage0-closure-report.md` |
| 阶段 1 | signed | 证据 `docs/ops/stage1-exit-evidence.md` V1.3；九条全部通过 |
| 阶段 2 | signed | 证据 `docs/ops/stage2-exit-evidence.md` V1.1；owner 2026-12-01 签署，阶段关闭 |
| 阶段 3 | 进行中 | 第一增量 `T-3-001` 已收口（`0.3.2`），证据 `docs/ops/stage3-evidence.md`；出口待 `T-3-002`、`T-3-003` 与后半段门禁 |
