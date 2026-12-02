# 阶段 4 前置 · T-4-005 证据：插件运行时对齐底座（A-07）

版本：V1.0（2026-12-02）

状态：生效。

范围：评估 P1-1（插件运行时是第二套协议，未 import 底座四包）。

依据：`code-design-assessment-2026-12-01.md` §4 P1-1、§9；`docs/adr/A-07-extension-layer.md`；规划 §15.2–§15.3、§17。

责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-02 | L1 | 首版：底座四包就位、摘要口径统一、装载前对账与卸载序自检；账本迁移单列 T-4-006 |

***

## 1 底座四包就位

`internal/basecopy/l1/` 新增 `pluginloader`、`pluginlifecycle`、`pluginledger`、`pluginsignature` 四个包，逐字复制自 `hornet-base`（仅 import 前缀按切片规范改写，头部标 `source: hornet-base`）。复制区清单随之重生成：155 文件 / 1 296 639 字节（原 151 / 1 275 919）。

复制不是目的，**接上真实调用**才是。本轮接上三处：

| 底座包 | 接入点 | 作用 |
| --- | --- | --- |
| `pluginsignature` | `pluginhost.Digest` + `tools/plugin-manifest` | 摘要口径只有一套，运行时与签名工具同源 |
| `pluginloader` | `pluginhost.LoadAll` 前的 `checkLoader` | 装载前整体对账，不一致就一个都不装 |
| `pluginlifecycle` | `pluginhost.rollback` 的 `unloadOrderOK` | 卸载序是否严格 LIFO 由状态机判定，不靠人看 |

## 2 摘要口径：一次真实的双口径事故

`pluginhost.Digest` 与 `tools/plugin-manifest` 各自写了 `sha256(id@version)`，从来没人对过两者是否一致。本轮把运行时改走 `pluginsignature.ContentDigest` 之后，`g02_slice` 的 echo 回合直接失败——读 challenge 超时：

```
g02_slice: FAIL — echo 回合失败: 读 challenge 失败：read tcp 127.0.0.1:64973->127.0.0.1:64968: i/o timeout
```

栈是 stash 后基线复跑确认的：HEAD 全绿、改动后必失败。根因是 `ContentDigest` 带 `contentTag` 前缀，与工具自算的裸 sha256 不同——运行时按底座口径算出的 digest 与已签产物对不上，插件装载失败，服务起得来但回合跑不通。

修法不是回退，而是把工具也接到同一口径（`tools/plugin-manifest` 的 `digest` 改为调用 `pluginsignature.ContentDigest`），然后重签清单：`build/plugins.signed.json` 与 `build/plugins.sig` 字节变化，`build/plugins.pub` 与 `key_id` 不变（私钥未换），`-verify` 通过。

这条事故本身值得记下来：**工具自己 verify 通过不等于口径正确**——签与验都在工具里，两边错得一样就永远看不出来。只有运行时按另一套口径去验，或者按底座向量交叉核对，才暴露得出来。

## 3 装载前对账：fail-closed 提前到装载之前

原来 `pluginhost` 的判定散在 `loadOne` 里，是逐项的：清单里多一个没工厂的 id，要轮到它才报；工厂里多一个清单外的 id，更是要等有人 `Register` 之后才可能被发现。

`checkLoader` 把三张表交给 `pluginloader.Load` 整体对账：`StartOrder`（清单顺序）、`Bindings`（id/摘要/版本）、`Available`（运行期已注册工厂）。任一处不自洽即 `CONFIG_FORBIDDEN`，映射为 `PLUGIN_RUNTIME_ADD_FORBIDDEN`，**一个都不装**。

测试：`TestLoaderRejectsUndeclaredFactory`（注册清单外的 `ghost` 工厂 → 装载整体失败且 `Loaded()` 为空）。

## 4 卸载序自检：从"构造上应该对"变成"可计算"

P1-2 把 `rollback` 改成按 `h.order` 逆序，靠的是结构性保证：遍历反过来走，顺序自然对。但以后若有人加并行卸载、或改成按依赖图卸，代码看着还是对的，顺序已经不对了。

`unloadOrderOK` 把真实装载序（`loadedOrder`）与实际卸载序（`ids`）交给 `pluginlifecycle.VerifyOrder` 做栈配对。这是断言式检查——构造上恒真；一旦不真，就是有人改了遍历方式没改语义，直接返回错误而不是继续卸。

实现时踩过一个坑：装载序与卸载序两个循环原本共用一个 `seen` map，第一层已经把 id 标成见过，第二层就全跳过，卸载列表变空，自检报"不是 LIFO"、回滚没执行。`TestLoadFailureRollsBack` 抓住。两段各用各的 `seen`。

测试：`TestUnloadOrderOK`（严格逆序真、换位假、多一个假、空真）、`TestLoadFailureRollsBack`（回归）。

## 5 边界：账本没有迁（T-4-006）

`pluginledger` 已复制就位，但没有接进生产装配。原因不是时间，是接口形状不同：

- 它要 `groupcommit.Lander` 与持久落盘端（`factsink` 的 `DurableSink`），而 `pluginhost` 现在是自建的 `pluginledger.ndjson` 单文件 prev 链。
- 事件类型 `plugin/loaded` / `plugin/unloaded` 走 `audit` 包，落到会话链；现有 G-12a 断言的是 `pluginledger.ndjson` 的链完整性与行内容。
- 直接替换会同时动 `app.openPlugins` 装配、G-12a 判据与既有数据文件的迁移路径，一轮内必然连锁变红。

因此 P1-1 在本轮记为**部分关闭**：摘要、装载顺序、生命周期三项已由底座判定，账本一项列为 T-4-006（含迁移既有 ndjson 与 G-12a 判据改写）。

## 6 复跑结论

| 检查 | 结果 |
| --- | --- |
| `go build ./...` / `go vet ./...` / `gofmt` | 通过（basecopy 除外） |
| `go test ./...` | 全绿 |
| `g00_docs` / `g01_contract -mode=ci` / `g02_slice` / `g03_lifecycle` / `g04_turn` / `g05_model` / `g12_extension` | 全部 PASS |
| `plugin-manifest -verify` | 签名与清单一致 |
