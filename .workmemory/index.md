# 记忆索引

版本：V1.6（2026-12-02）

状态：生效。

范围：`.workmemory/` 各文件的用途与活跃任务清单；不存结论正文。

| 主题 | 文件 | 说明 | 最近更新 |
| --- | --- | --- | --- |
| 长期结论 | `MEMORY.md` | 稳定约定、结论与指针 | 2026-12-01 |
| Agent 注册 | `agents.md` | agent-id、角色、状态、心跳 | 2026-12-01 |
| 决策状态 | `decisions.md` | D-01～D-16 状态与指针 | 2026-12-01 |
| 未决问题与阶段出口 | `open-questions.md` | 未决项、决策与门禁状态、阶段出口记录 | 2026-12-01 |
| 任务 | `tasks/` | 任务卡，一任务一文件 | 2026-12-01 |
| 交接 | `handoffs/` | 任务交接段（不入库） | — |
| 会话日志 | `sessions/<agent-id>/` | 单 Agent 当日日志 | 2026-12-01 |
| 待折叠提案 | `inbox/` | 共享记忆变更提案（不入库） | — |
| 归档 | `archive/` | 30 天以上日志与已关闭任务 | — |

## 任务

| task_id | scope | owner | status |
| --- | --- | --- | --- |
| T-0-001 | A-01 启动顺序、准入点、终态表、错误码与 `hbs/9` | main | done |
| T-0-002 | A-02～A-05 核心机制 ADR | main | done |
| T-0-003 | A-06 复制边界、来源与 `fork-manifest` | main | done |
| T-0-004 | A-07 拓展层边界 | main | done |
| T-0-005 | G-00 registry、门禁挂载与能力矩阵 | main | done |
| T-0-006 | `hbs/9` 变更清单、向量重签与冻结基线 | main | done |
| T-0-007 | 阶段 0 spike 与复制闭包规模报告 | main | done |
| T-1-001 | 阶段 1 单入口、工作目录与实例锁（F-01、F-07） | main | done |
| T-2-001 | 阶段 2 耐久队列与生命周期（F-04、F-10、G-03） | main | done |
| T-3-000 | 阶段 3 前置对账与账本收口（C1–C4） | main | done |
| T-3-001 | 阶段 3 第一增量：模型治理、准入与回合编排（G-04 / G-05） | main | done |
| T-3-002 | 阶段 2 遗留接管：管理面计数器与 Windows 显式 DACL | main | done |
| T-3-004 | 阶段 3 第三增量：长期记忆 durable 后端与 G-12c | main | done |
| T-3-005 | 阶段 3 第四增量：记忆召回接线面（已装配到 Server） | main | done |
| T-3-006 | 阶段 3 第五增量：插件运行时 pluginhost 与 G-12a（参照 dsh） | main | done |
| T-3-007 | 阶段 3 第六增量：插件签名工具链与 Server 装配 | main | done |
| T-3-008 | 阶段 3 第七增量：上下文截断与溢写（context.spill） | main | done |
| T-3-009 | 阶段 3 第八增量：100 回合对账与粗压测报告 | main | done |
| T-3-010 | 阶段 3 第九增量：只读 Web 控制台（G-12b）与阶段出口 | main | done |
| T-3-011 | 阶段 3 第十增量：工具与上下文接线（wiring） | main | done |
| T-4-000 | 阶段 4 前置：代码设计评估 P0/P1 收口 | main | done |
| T-4-001 | 阶段 4 前置：P0 修复（结算崩溃恢复、取消计费、spill 转发） | main | done |
| T-4-002 | 阶段 4 前置：配置 fsync、run_id fail closed、远程盘拒启、插件回滚 LIFO | main | done |
| T-4-003 | 阶段 4 前置：复制区清单进 CI、G-03/G-04 收回过度声明 | main | done |
| T-4-004 | 阶段 4 前置：记忆写入口（管理面）与控制台生产装配 | main | done |
| T-4-005 | 阶段 4 前置：插件运行时对齐底座（A-07 摘要 / 装载 / 生命周期接线） | main | done |
| T-4-006 | 阶段 4 前置：插件账本归因进审计链，G-12a 双轨交叉断言 | main | done |
| T-4-007 | 阶段 4：G-06 备份与 manifest（第一增量：离线快照 / 清单 / 校验 / 保留完成；协调层与门禁待做） | main | in_progress |
| T-4-008 | 阶段 4：G-07 恢复、重放与恢复演练 | main | pending |
| T-4-009 | 阶段 4：G-11 自检、对账与自修补 | main | pending |

`T-4-000` 已关闭；阶段 4 可开工，正式任务卡 `T-4-007`～`T-4-009` 已建。评估见 `docs/ops/code-design-assessment-2026-12-01.md` V1.1，残余边界见 `tasks/T-4-000.md`。
