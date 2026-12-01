# 阶段 3 · T-3-011 证据：工具与上下文接线

版本：V1.0（2026-12-01）

状态：生效。

范围：`internal/harness/wiring` 的落地记录——允许面、可见面、审批挂载点、上下文外置阈值从闭包读一次，装配层据此拒启或放行；判据由 `tools/gate/g12_extension` 的 `checkWiring` 承担。

依据：《项目规划方案》§5.4（生效值）、§14.2（阶段 3 交付「工具与上下文接线」）；`build/gate-registry.json`。

责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L1 | 首版：接线层实现、装配改动、判据与口径 |

***

## 1 为什么要这一层

装配处原来有三份各自为政的常量：`VisibleCaps: []string{"echo"}`（硬编码）、`toolsAllow()`（自己读闭包）、审批挂载点与上下文外置阈值则根本没读。同一件事三处定义，改一处就会与另外两处对不上。`wiring` 把它们收成一份 `Settings`。

| 键 | 来源 | 用途 |
| --- | --- | --- |
| `Allow` | `settings.tools.allow` | 允许派发的 slot，直接给 `AuthOptions.ToolsAllow` |
| `Deny` | `settings.tools.deny` | 拒绝面；非空即拒启（尚未实现，不静默忽略） |
| `ApprovalMount` | `capabilities.actuate.approval_mount` | 受控动作挂载点，必须是 `approvalmounts` 里真注册过的 |
| `NodeDeclare` / `FallbackChain` | `capabilities.*` | 声明面，供后续降级顺序使用 |
| `SpillMaxBytes` | `settings.context.spill_max_bytes` | 上下文外置阈值：`0` 不外置，`(0, 4096)` 拒启 |

## 2 判据（`checkWiring`）

- **读真闭包**：`cl-82d6baa780985283` 的允许面为 `["echo.route"]`，`Check()` 通过。
- **可见面两向卡**：`VisibleCaps(["echo.route","act","spill"])` 只返回 `echo.route`——运行时多出来的（`act`、`spill`）不宣称；场景允许但本端没有的也不宣称；空允许面返回 `nil`（fail-closed）。
- **三类拒启**：`tools.deny` 非空、审批挂载点不存在、外置阈值小于插件内联上限 4096，各有独立断言。
- **行为层**：`context.spill` 真插件 + 真目录，9000+ 字节正文外置后，回填文本不含正文尾部标记 `TAILMARK` 且长度小于 2000，`<data>/spill/*.bin` 恰好一份；短上下文仍然直通提供方。

## 3 装配改动

- `app/server.go`：`wiring.Load` 与 `wiring.Check` 在插件装配之后、认证面之前执行，失败即关写端、关治理链、拒启；`VisibleCaps` 改由 `wire.VisibleCaps(runtimeCaps())` 给出，`ToolsAllow` 用 `wire.Allow`。
- `Provider` 外面套 `wiring.WrapProvider(..., wire.SpillMaxBytes, spillFunc(plugins))`：阈值 `0` 时原样返回，未配置的场景与本轮之前逐字节相同。
- 删掉 `app/server.go` 里的 `toolsAllow()`——它是同一件事的第二定义。

## 4 口径与边界

- **`tools.deny` 未实现**：现在只在声明非空时拒启。理由：静默忽略等于「用户以为禁了、其实没禁」，比拒启危险。
- **可见面从 `echo` 换成 `echo.route`**：这是闭包的真值，也意味着「客户端能被怎么样」开始由场景决定，不再是代码里的常量。
- **外置装饰的是整段回合输入**：阈值默认不开（闭包里没有该键即为 0），生产路径未变；按段清洗上下文要等上下文装配面成型。
