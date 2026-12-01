# .workmemory — 工作记忆入口

版本：V1.1（2026-12-01）

状态：生效。

范围：Agent 工作记忆的目录、读写顺序与协作快速规则。

依据：`docs/standards/engineering.md` §7。

责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L1 | 首版：记忆目录迁移与多 Agent 协议入口 |
| R2 | 2026-12-01 | L1 | 补运行模式：单 Agent（默认）与协作模式，两套强度按并发度选 |

***

## 1 目录

```
.workmemory/
├─ MEMORY.md      # 长期结论与指针（单写，≤3000 字）
├─ index.md       # 记忆索引
├─ agents.md      # Agent 注册表与当前运行模式
├─ decisions.md   # D-xx 状态与指针
├─ open-questions.md
├─ tasks/         # 任务卡
├─ handoffs/      # 交接
├─ sessions/      # <agent-id>/YYYY-MM-DD.md
├─ inbox/         # 共享文件变更提案（协作模式用）
├─ locks/         # 单写者锁（协作模式用）
└─ archive/       # 30 天以上日志与已关闭任务
```

## 2 运行模式

当前模式写在 `agents.md` 表头，两种强度见规范 §7.0：

| 模式 | 什么时候用 | 差别 |
| --- | --- | --- |
| 单 Agent（本仓库当前） | 一个 Agent 独占工作区 | 免锁、免提案，共享文件直写；日志、任务卡、收口结论照写 |
| 协作 | 两个及以上 Agent 并发写 | 启用 `locks/` 单写者与 `inbox/` 提案，租约到期才可接管 |

`inbox/`、`locks/`、`handoffs/` 里的 `.gitkeep` 是占位：单 Agent 模式下它们是空的，不是「协议没写」。

## 3 快速规则

1. 读：`MEMORY.md` → `index.md` → `agents.md` → 任务卡 / 交接 → 自己的最近日志。
2. 写：单 Agent 模式直写共享文件并在当日日志留一行；协作模式只写自己的 `sessions/`、任务卡、交接与 `inbox/`。
3. 认领：先建任务卡；协作模式再加 `locks/task-<id>.lock`，租约未过期不得抢占。
4. 交接：写 `handoffs/<task-id>.md`，包含目标、已完成、下一步、阻塞、文件、关联编号。
5. 冲突：方案 > ADR > 实测 > Agent 推断；保留双方条目，标记 `superseded`。
6. 禁止：密钥、令牌、`user_sig`、用户正文；禁止复制契约值与方案原文。

完整协议见 `docs/standards/engineering.md` §7。
