# Agent 注册表

版本：V1.1（2026-12-01）

状态：生效。

范围：Agent 身份、角色、心跳与当前运行模式；协议见 `docs/standards/engineering.md` §7。

责任人：jakylee

运行模式：**单 Agent**（一个 Agent 独占工作区；免锁与 `inbox/` 提案，共享文件直写并在当日日志留一行）

| agent-id | 角色 | 主机 | 启动时间 | 最后心跳 | 状态 |
| --- | --- | --- | --- | --- | --- |
| main | implementer / steward | local | 2026-12-01 | 2026-12-01 | active |

## 规则

* 首次写入前必须登记；`agent-id` 只用小写字母、数字与 `-`。
* 角色取 `implementer`、`reviewer`、`docs`、`steward`、`owner`；可兼任，但必须在条目中写清当前角色。
* 心跳周期不超过任务租约的 1/3；超过 3 个周期无心跳视为失联。
* 失联 Agent 的任务按工程规范 §7.6 接管，不得静默覆盖。
