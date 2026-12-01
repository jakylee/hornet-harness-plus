# 运维文档索引

版本：V1.10（2026-12-01）

状态：生效。

范围：部署、备份、恢复、发布、回滚与故障处理的运维文档入口。

依据：《项目规划方案》§10、§11、§12、§14；`docs/standards/engineering.md` §2.2。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L1 | 首版：建立运维文档索引与计划项 |
| R2 | 2026-12-01 | L1 | 增加密钥托管与丢钥处置条目（规划 §10.5） |
| R3 | 2026-12-01 | L1 | 登记阶段 0 复制闭包规模报告 |
| R4 | 2026-12-01 | L1 | 新增 Windows 服务清单与阶段 0 出口评审 |
| R5 | 2026-12-01 | L1 | 登记阶段 1 出口证据复核（4 项待补） |
| R6 | 2026-12-01 | L1 | 新增生命周期、实例锁与轮换运维说明（阶段 2 交付） |
| R7 | 2026-12-01 | L1 | 登记阶段 2 出口证据（九条逐条取证，待签署） |
| R8 | 2026-12-01 | L1 | 阶段 2 出口签署（V1.1 accepted），阶段 2 关闭 |
| R9 | 2026-12-01 | L1 | 登记阶段 0–2 实施评判意见（复跑证据、问题清单与阶段 3 准入条件） |
| R10 | 2026-12-01 | L1 | 补登 `stage1-entry-review.md`（此前遗漏）；登记文档与编码纪律完备性检查 |
| R11 | 2026-12-01 | L1 | 登记阶段 3 第一增量证据（T-3-001，G-04 / G-05 转 active） |
| R12 | 2026-12-01 | L1 | 登记阶段 3 第二增量证据（T-3-002，管理面计数器与显式 DACL）；`windows-service.md` 补 ACL 小节（D-17） |
| R13 | 2026-12-01 | L1 | 登记阶段 3 第三增量证据（T-3-004，durable 后端与 G-12c 转 active） |
| R14 | 2026-12-01 | L1 | 登记阶段 3 第四增量证据（T-3-005，记忆召回接线面；服务端装配未完成） |
| R15 | 2026-12-01 | L1 | 登记阶段 3 第五增量证据（T-3-006，插件运行时与 G-12a 转 active，参照 dsh） |

***

## 1 索引

| 文档 | 内容 | 状态 |
| --- | --- | --- |
| `backup-restore.md` | 静默快照、manifest、外部目标、恢复演练 | planned |
| `release-and-rollback.md` | 签名发布、试运行、确认切换、回滚 | planned |
| `lifecycle-and-locks.md` | 启停、排空、退出码、实例锁、管理面探活、身份与 bundle 轮换 | draft |
| `admin-api.md` | loopback 管理面端点、鉴权、排障 | planned |
| `incident-runbook.md` | 审计断点、备份失败、双实例、密钥轮换处置 | planned |
| `key-escrow.md` | Server 身份私钥独立托管、恢复与丢钥处置 | planned |
| `windows-service.md` | Windows SCM 服务、`hornetctl` 服务管理、安装 / 升级 / 卸载清单 | draft |
| `stage1-entry-review.md` | 阶段 0 出口复核与阶段 1 准入确认 | signed |
| `stage1-exit-evidence.md` | 阶段 1 九条出口条件证据 | signed（V1.3） |
| `stage3-t3-006-evidence.md` | 阶段 3 第五增量（T-3-006）：插件运行时与 G-12a 取证 | 生效 |
| `stage3-t3-005-evidence.md` | 阶段 3 第四增量（T-3-005）：记忆召回接线面取证 | 生效 |
| `stage3-t3-004-evidence.md` | 阶段 3 第三增量（T-3-004）：长期记忆 durable 后端与 G-12c 取证 | 生效 |
| `stage3-t3-002-evidence.md` | 阶段 3 第二增量（T-3-002）：管理面计数器与 Windows 显式 DACL 取证 | draft |
| `stage3-evidence.md` | 阶段 3 第一增量（T-3-001）交付与验收取证、门禁口径与已知边界 | draft |
| `stage2-exit-evidence.md` | 阶段 2 九条出口条件证据、交付清单与遗留 | signed（V1.1） |
| `stage0-exit-review.md` | 阶段 0 出口评审、D-04 签署值与移交事项 | signed |
| `stage0-closure-report.md` | 阶段 0 复制闭包规模、F 改动面与 subtree 裁决输入 | draft |
| `implementation-assessment-2026-12-01.md` | 阶段 0–2 实施评判、复跑证据、问题清单与阶段 3 准入意见 | issued |
| `discipline-review-2026-12-01.md` | 文档与编码纪律完备性检查、缺口清单与最小补齐集 | issued |

## 2 规则

* 运维文档只写操作步骤、判据与回滚，不复述设计理由；设计理由引用规划方案章节。
* 所有命令必须可直接复制执行，变量用 `<...>` 占位。
* 涉及破坏性操作（恢复、删除、轮换）必须写明前置检查、影响范围与回滚路径。
* 新增或废弃文档时同步更新本文索引。
