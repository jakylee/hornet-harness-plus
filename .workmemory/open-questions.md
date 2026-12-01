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
| `hbs/9` 变更清单 | approved | owner 签署三项差异与冻结程序；域分离标签字节不变 |
| `hbs/9` 冻结 | pending | `vector_sha256` 与 `face_digest` 为空；完成重签并填 `frozen_at` 后转 `frozen` |
| D-04 重估 | pending | 闭包规模报告已出；工期数字待 owner 依据插件、记忆（含 durable）、Web 三项裁决 |
