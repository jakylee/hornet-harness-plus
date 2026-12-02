# 阶段 4 前置 · T-4-004 证据：记忆写入口与 Web 控制台生产装配

版本：V1.0（2026-12-02）

状态：生效。

范围：评估 P1-4（长期记忆只有召回半边接生产）与 P1-5（Web 控制台未接生产装配）。

依据：`code-design-assessment-2026-12-01.md` §4；A-07 §3（控制台只读）；规划 §17.1。

责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-02 | L1 | 首版：写入口落管理面、控制台进装配层 |

***

## 1 P1-4：记忆从「只被读」变成「可写、可删」

`memrecall.Bridge` 补三个方法，全部走 `memorygovernance` 治理端口：`Write`（返回摘要）、`Forget`（级联删除，返回删除数）、`Expire`（清过期，返回 key 列表）。绕过端口直接写后端是被禁止的——scope 校验、保留期、审计事件、fail-closed 都在端口里，绕过去就是「库里有数据、链上没事件」。

生产调用点：`internal/harness/memoryadmin` 挂在管理面的 `/memory/write`、`/memory/forget`。约束全部 fail-closed：

| 约束 | 不满足时 |
| --- | --- |
| 只接受 POST | 405 + `Allow: POST` |
| 必须带 `X-Memory-Reason` | 400，且**不落库** |
| body ≤ 64 KiB | 413 |
| 后端/治理报错 | 500，不吞成 200 |

为什么放管理面而不是塞进 `/status`：`/status` 的只读契约是 G-03 的断言对象，往里加写会把它变成一句空话。`health.ServeExtra` 因此单开一路：health 的 handler 原样挂 `/`，记忆写挂 `/memory/`。

测试：`TestWriteRequiresReason`、`TestWriteOK`、`TestWriteErrorIsNot200`、`TestOnlyPost`。

## 2 P1-5：控制台从「只有包和门禁」变成「装配层真会起」

- `config.Server` 新增 `console_listen` / `console_token`；两者都非空才启动，**没有默认令牌**——一个默认能打开的控制台等于默认暴露。
- `app/server.go` 在管理面之后启动：回环校验在 `webconsole.New` 内，令牌缺失或非回环即拒启并关停；`Status` 回调接真实 `version` / `closure_id` / 账本回合数 / readiness，不再是门禁里的假数据。
- 启动输出多一行 `console <addr>（只读，Bearer 令牌）`。

## 3 边界（不夸大）

- 控制台的 `sessions` 仍取 0：会话计数在 `counters` 里是可读的，但控制台的 Status 只给了三个数，多挂一个读源要么同源要么别挂——留待统一。
- 记忆写入没有批次与幂等键：同一 `key` 重复写是覆盖，`reason` 进审计。批量导入属运维脚本，不在本批。
- 反思出口（`Settle`）仍是 `ErrReflectNotConnected`：那是阶段 4 认知层，不是本批的范围。
