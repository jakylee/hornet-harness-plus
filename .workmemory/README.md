# .workmemory — 工作记忆入口

版本：V1.0（2026-12-01）

状态：生效。

范围：Agent 工作记忆的目录、读写顺序与多 Agent 协作快速规则。

依据：`docs/standards/engineering.md` §7。

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L1 | 首版：记忆目录迁移与多 Agent 协议入口 |

***

## 1 目录

```
.workmemory/
├─ MEMORY.md      # 长期结论与指针（steward 单写，≤3000 字）
├─ index.md       # 记忆索引
├─ agents.md      # Agent 注册表
├─ decisions.md   # D-xx 状态与指针
├─ open-questions.md
├─ tasks/         # 任务卡
├─ handoffs/      # 交接
├─ sessions/      # <agent-id>/YYYY-MM-DD.md
├─ inbox/         # 共享文件变更提案
├─ locks/         # 单写者锁
└─ archive/       # 30 天以上日志与已关闭任务
```

## 2 快速规则

1. 读：`MEMORY.md` → `index.md` → `agents.md` → 任务卡 / 交接 → 自己的最近日志。
2. 写：只写自己的 `sessions/<agent-id>/`、任务卡、交接与 `inbox/`；共享文件由 steward 持锁写。
3. 认领：先建任务卡或拿 `locks/task-<id>.lock`；租约未过期不得抢占。
4. 交接：写 `handoffs/<task-id>.md`，包含目标、已完成、下一步、阻塞、文件、关联编号。
5. 冲突：方案 > ADR > 实测 > Agent 推断；保留双方条目，由 steward 标记 `superseded`。
6. 禁止：密钥、令牌、`user_sig`、用户正文；禁止复制契约值与方案原文。

完整协议见 `docs/standards/engineering.md` §7。
