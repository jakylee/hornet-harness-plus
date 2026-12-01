# 阶段 3 第三增量证据（T-3-004：长期记忆 durable 后端与 G-12c 判据）

版本：V1.0（2026-12-01）

状态：生效。

范围：`T-3-004` 一项交付——长期记忆的 durable 后端 `internal/harness/memorystore`，以及子判据 G-12c 的门禁 `tools/gate/g12_extension`。

依据：《项目规划方案》§13.3、§17.1、§15 阶段 3；`docs/ops/stage3-evidence.md`；`build/gate-registry.json` G-12。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L1 | 首版：durable 后端与 G-12c 门禁取证（G-12c 转 active，父判据 G-12 保持 planned） |

***

## 1 交付：durable 后端在哪儿、不做什么

| 项 | 落点 | 判据 |
| --- | --- | --- |
| 实现 | `internal/harness/memorystore` | 只实现 `memorygovernance.Backend`（同时满足 `forgetcascade.Copy`），共 7 个方法 |
| 落盘 | `<data>/memory/entries.ndjson` | `put` / `del` 各一行，先 fsync 再改内存；重放即恢复 |
| 删除 | 追加 tombstone | 重放后不复活（`TestExpireDropsAndTombstones`） |
| 坏行 | 拒绝启动 | 与账本 / 注册表同一条纪律：坏行当"没记过"等于删文件即可清空记忆（`TestCorruptLineRejects`） |
| 不做 | 召回算法、跨用户判定、事件 | 全部留在 `memory*` 治理端口，本包不复制任何一条 |

**结论**：后端只有一种能力——按 key 存、按摘要回、按 key 删、按 scope 数。凡是"谁能看"的问题都不在这里回答。

## 2 G-12c 三条判据与门禁取证

| 判据 | 门禁断言 | 结果 |
| --- | --- | --- |
| scope / 保留 / forget cascade | 写 → 召回命中 → 同名跨用户召回为空 → 缺 `reason` 的 forget 被拒且零删除 → 合法 forget 级联清单含 `durable.ndjson`、残留 0、`Count=0` | 通过 |
| durable 后端经 `memory*` 治理端口落事件 | 写 / 召回 / 删除分别产 `memory/write`、`memory/recall`、`memory/forget`；审计注入失败后召回返回错误且命中为 0（fail-closed） | 通过 |
| 无第二召回协议 | 扫描 `internal/harness/**/*.go`：不得引用 `llmprecall`，不得自建 `Recall(` 入口 | 通过 |
| durable 语义 | 关库重开后条目仍在，重放行数与写入后一致；TTL 过期经 `Port.Expire` 清掉且 `Count=0` | 通过 |

本地命令：

```bash
go run ./tools/gate/g12_extension
go test ./internal/harness/memorystore/
```

## 3 边界与遗留

- **未接入回合**：本增量只交付后端与判据，召回注入点（回合开始前经治理端口召回、注入失败即降级）尚未接线，另立任务卡处理，不在本证据内宣称。
- **未接场景配置**：durable 召回要求场景显式声明（`Policy.DurableRecall`），配置面开关随注入点一并落。
- **G-12a 插件、G-12b Web**：仍未实施，父判据 G-12 保持 `planned`；门禁对这两项显式打印 SKIP，不假装通过。

## 4 影响面

| 项 | 变化 |
| --- | --- |
| `build/gate-registry.json` | G-12c 转 `active` 并加 `notes`；summary `active` 7 / `planned` 8（总判据数仍 15） |
| `tools/ci/check.sh` | 增加 `go run ./tools/gate/g12_extension` |
| `release.json` / `README.md` / `CHANGELOG.md` | 版本 0.3.4 |
