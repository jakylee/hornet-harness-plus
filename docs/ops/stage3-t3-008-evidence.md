# 阶段 3 第七增量证据（T-3-008：上下文截断与溢写）

版本：V1.0（2026-12-01）

状态：生效。

范围：`T-3-008` 交付——`context.spill` 插件（截断阈值、溢写、配额、摘要校验）、装配进清单，G-03 账本断言扩到两插件与顺序。

依据：《项目规划方案》§15 阶段 3「工具与上下文接线（capability / approval / ports、截断与 spill）」。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L1 | 首版：截断与溢写口径、配额 fail-closed、装配与账本顺序断言 |

***

## 1 口径

| 判据 | 实现 | 依据 |
| --- | --- | --- |
| 小正文不落盘 | ≤4096 字节直接内联返回 | 小结果写盘只是把内存问题换成 IO 问题 |
| 大正文溢写 | 落 `<data>/spill/<kind>-<digest16>.bin`（0600、fsync），返回摘要、字节数、前 512 字节预览 | 正文不进上下文，只进引用 |
| 取回校验 | `Get(id)` 校验文件摘要，改过即拒 | 溢写是证据，不是缓存 |
| 配额 fail-closed | 超 64 MiB 返回 `SPILL_FULL`，不删旧文件 | "悄悄丢旧证据"比"这一轮降级"严重 |
| 重启连续 | `Load` 统计目录已有占用 | 配额不能靠重启清零 |

## 2 装配与取证

- `internal/harness/pluginbuiltin/ctxspill.go`：ID `context.spill`，`Load` 建目录并计占用，`Unload` 只清就绪位（文件保留）。
- 清单 `build/plugins.json` 增 `context.spill@0.1.0 order=20`，重新签名（三件套已更新）。
- `app.openPlugins` 注册第二个工厂；G-03 6d 断言升级为：账本 ≥2 行 `load`、两个 id 都在、**memory.durable(order 10) 先于 context.spill(order 20)**。
- 单测 4 例：内联、溢写与取回、配额满、篡改拒绝。

## 3 边界（不宣称）

- **尚无消费者**：工具派发（capability/approval/ports）尚未在本仓库接线，溢写目前只有接口与自证，没有"回合里把超长工具输出写进 spill"的端到端链路。
- capability 声明校验（`capability.ValidateAll` / `CheckScene`）与审批链（approvalgate/mounts/queue）仍未装配，属下一张卡。
