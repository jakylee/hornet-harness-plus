# 阶段 3 第六增量证据（T-3-007：插件签名工具链与 Server 装配）

版本：V1.0（2026-12-01）

状态：生效。

范围：`T-3-007` 交付——构建期签名工具链 `tools/plugin-manifest`、`memory.durable` 插件化、插件宿主装配进 Server、G-03 增加账本断言。

依据：《项目规划方案》§15 阶段 3；`docs/ops/stage3-t3-006-evidence.md`。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L1 | 首版：签名三件套、插件装配、账本断言 |

***

## 1 签名工具链

| 子命令 | 作用 | 判据 |
| --- | --- | --- |
| `-keygen` | 生成 ed25519 密钥对，私钥写文件（0600） | 私钥不入库：本卡用临时目录里的密钥签产物 |
| 默认（签名） | 读 `build/plugins.json`，**摘要由工具算**（不允许源清单自填），规范化后签名 | 源清单里写错摘要会被工具覆盖，改版本号绕不过绑定 |
| `-verify` | 用 `plugins.pub` 的公钥验 `plugins.sig` 与清单 | 本机 `-verify` 通过；清单被改则失败 |

产物三件套纳入仓库：`build/plugins.signed.json`、`build/plugins.sig`、`build/plugins.pub`。
私钥留在 `%TEMP%` 下，不提交；生产密钥轮换仍属管理面（未做）。

规范化规则（只含 `schema` 与 `plugins`，`plugins` 按 id 升序）在工具与 `pluginhost` 里**各写一遍**：
签名方与验证方独立实现，任一方漂移都会在 `-verify` 或启动时报错，而不是被同一份代码同时改错。

## 2 记忆插件化与装配

- `internal/harness/pluginbuiltin`：`memory.durable` 插件的 `Load` 打开 `<data>/memory/entries.ndjson` 与治理端口，`Unload` 关句柄；审计链适配器一并搬到这里。
- `internal/harness/app/memory.go`：`openPlugins` 读三件套 → `pluginhost.New` → 注册工厂 → `LoadAll`；缺任一产物**拒绝启动**（没有签名的清单等于谁都能改插件集合）。
- `RunServer`：`AuthOptions.Cognition = plugins.Memory.Bridge()`；关闭时逆序卸载并关账本。
- `pluginhost` 增加 `Instance(id)`：装配方需要拿到能力句柄，但"能不能装"仍由清单与宿主决定。

## 3 门禁取证

G-03 新增 6d：启动后 `<data>/plugin/pluginledger.ndjson` 至少一行 `load`，且必须含 `memory.durable`，
账本链用 `pluginhost.VerifyLedger` 校验。与 6c 合起来是两句话：先证"默认关"，再证"确实装上了"。

## 4 边界（不宣称）

- 只有**一个**插件（`memory.durable`）；插件面还没有第二类能力可装，"插件生态"不成立。
- 生产密钥管理与轮换未做；私钥当前是构建期临时密钥。
- G-12b Web 控制台仍 `planned`。
