# 未决问题

版本：V1.1（2026-12-01）

状态：生效。

> 2026-12-01 owner 已关闭 D-01～D-16，详见 `decisions.md` 与规划 §19。当前无阻塞阶段 0 的未决项；D-04 的工期在阶段 0 闭包规模报告后重签。

| 编号 | 问题 | 结论 |
| --- | --- | --- |
| D-06 | 平台优先级 | 修改为 Windows Server 优先，随后 Linux Server + Windows/Linux Client |
| D-08 | 浏览器写面、插件运行时、长期记忆编排 | 修改为拓展层实现；复用底座插件包与 `memory*`，不引入第二套协议/身份/存储 |
| D-16 | 复制代码命名 | 保留上游命名；G-01 逐字比对，不再要求 rename-map |

关闭后已同步：`decisions.md` 状态、规划 §19、当日日志与 ADR 索引。后续若出现新决策，按 D-17 起递增。

## 阶段 0 签署记录

| 项 | 状态 | 说明 |
| --- | --- | --- |
| A-01～A-07 | accepted | owner 于 2026-12-01 签署；ADR 索引已同步 |
| `hbs/9` 变更清单 | frozen | 三项差异与冻结程序已签；77 批次 / 1108 例重签，全量 `vector_sha256` 入库 |
| `hbs/9` 冻结 | frozen | `face_digest` 已补齐七面并三方校验（2026-12-01）；产物 `contract/conformance/A.json`、`B.json` |
| D-04 重估 | signed | 插件 3–4、记忆（含 durable）6–8、Web 2–3；阶段 3 合计 19–25；总计 50–70 工程日 |
| A-06 subtree 裁决 | signed | 默认复制闭包，不启用 `git subtree` |
| G-00 docs | active | `tools/gate/g00_docs` 本地通过，`.github/workflows/gates.yml` 已接入 |
| G-01 contract | skeleton | 检查器通过；patch 前向重放与 CI 属阶段 1 |
| Unix 锁 | passed | WSL `Ubuntu-22.04` 实机四项断言通过 |
| Windows 服务清单 | done | `docs/ops/windows-service.md` 已落稿，实现属阶段 5 |
| 阶段 0 出口 | signed | 2026-12-01；评审见 `docs/ops/stage0-exit-review.md` |
| 阶段 1 出口 | pending | 证据 V1.2 九条通过；待 owner 签署 |
