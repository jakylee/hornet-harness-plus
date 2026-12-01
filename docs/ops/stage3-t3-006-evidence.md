# 阶段 3 第五增量证据（T-3-006：插件运行时 pluginhost，参照 dsh）

版本：V1.0（2026-12-01）

状态：生效。

范围：`T-3-006` 交付——`internal/harness/pluginhost`（构建期清单、签名、固定顺序、装载/卸载落账、禁运行期加入），子判据 G-12a 转 `active`。

依据：《项目规划方案》§15 阶段 3、§19；`build/gate-registry.json` G-12a；dsh `packages/extensions` 与 `packages/boot/plugin-manager` 的 README（`E:\Coder\deepseek-harness-master`，snapshot 2026-11-03，MIT）。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L1 | 首版：插件运行时与 G-12a 判据取证（参照 dsh 扩展立场） |

***

## 1 参照了什么、不参照什么

dsh 的扩展立场（`packages/extensions/README.md`、`cordis-host-runner/README.md`）可以归成三句：
**模型工具不创建动态定义**（"no model tool creates dynamic definitions"）、**持久插件由 Plugin
Manager 安装**、**信任态势显式声明**（依次：本进程 / 浏览器半边需审批 / 定义随重启消失）。

本仓库据此落的对应关系：

| dsh 的做法 | 本仓库的做法 | 理由 |
| --- | --- | --- |
| 定义注册表 + `define/run/stop/undefine` | 构建期清单 + `Register/Seal/LoadAll/Unload` | Go 侧没有可撤销的执行环境，运行期"定义"没有安全落点 |
| `node:vm` + `vmTimeoutMs` 沙箱 | **不执行外来代码**：插件是编译进二进制的工厂 | 没有等价沙箱就不假装有；这条差异写在这里，不在代码注释里含糊 |
| 定义随重启消失（进程内） | 清单随二进制固定，账本 `pluginledger.ndjson` 持久 | 装载事实必须可复算，"重启就查不到装了什么"不可接受 |
| 信任态势声明 | `key_id` + ed25519 签名，公钥由调用方注入 | 不内嵌开发密钥；生产密钥轮换走管理面（未做，见 §3） |

## 2 三条判据的落点与取证

| 判据 | 实现 | 门禁断言 |
| --- | --- | --- |
| 构建期固定顺序与签名 | 清单按 `(order, id)` 排序；签名覆盖规范化字节（按 id 排序后序列化） | 注册顺序 a→b 而装载顺序 `b,a`；改版本号不重签被拒；未知 `key_id` 返回 `PLUGIN_KEY_UNKNOWN` |
| 装载/卸载落 pluginledger | 每次 load/unload 写一行，`prev` 串链、fsync | 两次装载 + 一次卸载 = 3 行且链完整；篡改首行后 `VerifyLedger` 断链报错 |
| 禁运行期动态加入 | `Seal()` 之后 `Register` 返回 `PLUGIN_RUNTIME_ADD_FORBIDDEN`；清单外 id 返回 `PLUGIN_NOT_DECLARED` | 两条都断言；另有"清单有、二进制无工厂"的装载失败并回滚 |

单测：`pluginhost_test.go` 3 例（顺序与账本、失败回滚、篡改断链）。

## 3 边界（未完成，不宣称）

- **未装配到 Server**：`app` 尚未构造 `pluginhost`，因此当前二进制里"零插件"——本增量交付的是宿主与判据，不是"已装插件"。
- **密钥管理未做**：公钥注入接口就位，但构建期签名的产出（清单 + `.sig` + 公钥分发）还没有工具链；生产轮换属管理面。
- **G-12b Web 控制台**：仍未实施，父判据 G-12 保持 `planned`。

## 4 影响面

| 项 | 变化 |
| --- | --- |
| 新增包 | `internal/harness/pluginhost` |
| 门禁 | `tools/gate/g12_extension` 增 `checkPlugins`（G-12a）；子判据转 `active`，summary `active` 8 / `planned` 7 |
| 版本 | 0.3.6 |
