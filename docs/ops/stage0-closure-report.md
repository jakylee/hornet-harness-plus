# 阶段 0 复制闭包规模报告

版本：V0.2（2026-12-01）

状态：生效（阶段 0 证据；D-04 重估输入）。

范围：`hornet-base` 2026-11-30 快照的最小复制闭包、入口闭包、F 改动面与 `git subtree` 裁决输入。不包含拓展层新增实现的代码量估算。

依据：《项目规划方案》§4.5、§15；A-06；D-04、D-16。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L3 | 首版：闭包规模、F 改动面与 subtree 裁决 |
| R2 | 2026-12-01 | L3 | 补实际复制结果：69 包 / 146 文件 / 29,977 行；F-10 三文件；向量 77 批次 / 1108 例 |
| R3 | 2026-12-01 | L3 | 第 6 节标注为阶段 0 时点快照：F-04 / F-07 / F-10 已把分叉落在复制区内，当前计数与快照不同 |

***

## 1 方法

* 源：`hornet-base` HEAD `cdba73dca5fbff16c9d2415a48546fb34f3073f5`（2026-11-28），设计快照 2026-11-30。
* 包清单：`go list -deps` 后只保留 `github.com/jakylee/hornet-base/` 前缀的包，按目录去重。
* 文件与行数：只统计非 `_test.go` 的 `.go` 文件；行数按 `Get-Content | Measure-Object -Line` 逐文件累计。
* 剔除：`.box-agent-scratch` 副本、测试文件、生成物与 `target/`。
* 环境：Windows，Go 1.27.4；命令不写文件，只读参考快照。

## 2 结果

| 口径 | 起点 | 包数 | 非测试 Go 文件 | 行数 |
| --- | --- | --- | --- | --- |
| Walking Skeleton 闭包 | `internal/l2/hubsvc` + `internal/l2/nodeclient` 依赖 | 57 | 133 | 27,011 |
| Server + Client 入口闭包 | `cmd/hornetd` + `cmd/hornet-node` 依赖 | 71 | 148 | 30,998 |
| 参考仓库总包数 | `go list ./...` | 231 | — | — |

说明：

* Walking Skeleton 闭包不含 `providers`、`budgetapproval`、`release`、插件与记忆扩展包；入口闭包含 `providers`、`llmprecall`、`memorygovernance` / `memoryscopedim` / `memorysession`、`admin`，仍不含可选插件包与发布包。
* 阶段 3 / 5 的插件、durable 记忆、Web 控制台与发布签名会新增闭包；届时按同一方法重算。

## 3 F 改动面

按规划 §5.4 与 A-06 的落点，候选被改文件 17 个：

| F | 文件 |
| --- | --- |
| F-01 | `internal/l2/hubsvc/hub.go` |
| F-02 | `internal/l2/hubsvc/turn.go` |
| F-03 | `internal/l1/providers/providers.go`、`internal/l1/budgetapproval/budgetapproval.go`、`internal/l1/basemin/basemin.go` |
| F-04 | `internal/l2/nodeclient/pending.go`、`internal/l2/nodeclient/reconnect.go`、`internal/l2/nodeclient/turn.go`、`internal/l2/hubsvc/auth.go` |
| F-05 | `internal/l2/hubsvc/hub.go` |
| F-06 | `internal/l2/hubsvc/lock_unix.go`、`internal/l2/hubsvc/lock_windows.go` |
| F-07 | `internal/l2/hubsvc/sessions.go`、`internal/l2/hubsvc/ledger.go` |
| F-08 | `internal/l2/release/release.go` |
| F-10 | `internal/l2/wire/resume.go`、`internal/l2/wire/auth.go`、`internal/l2/wire/turn.go`、`contract/vectors/**` |

去重后 17 个 Go 文件；相对入口闭包 148 个文件约 11.5%，低于 A-06 的 20% 阈值。`contract/vectors/**` 不计入 Go 文件比例。

## 4 `git subtree` 裁决

按 A-06 §2.7：

* re-sync 演练尚未执行，暂未触发"patch 重放失败"；
* F 改动面 11.5%，未超过 20%；
* 入口闭包 71 个包 / 30,998 行，未超过 120 包 / 60,000 行。

结论：默认采用复制闭包，不启用 `git subtree`。该结论在 stage 1 实际复制并跑完两次 re-sync 演练后复核。

## 5 D-04 重估输入

D-04 工期重估必须分列三项，不得合并：

1. 插件运行时：构建期固定顺序、签名、生命周期、`pluginledger`、动态加入拒绝。
2. 长期记忆：`memory*` 接线、scope、截断 / spill、保留 / forget cascade、durable 后端。
3. Web 控制台：loopback / token / Origin、管理面代理、Client intent 转发。

本报告只给可复算规模与改动面，不替代 owner 的工期裁决；D-04 已于 2026-12-01 签署，签署值见 `docs/ops/stage0-exit-review.md` §3。

## 6 实际复制结果（2026-12-01）

> 时点快照：下表是阶段 0 收口当天的计数，用于 D-04 重估与 subtree 裁决，**不代表当前值**。
> 此后 F-04（`nodeclient` 源模式）、F-07（会话索引与账本持久化）、F-10（版本门槛）陆续把分叉落在复制区内，
> 当前计数以 `git ls-files internal/basecopy` 与 `internal/basecopy/COPY-RECORDS.json` 为准；
> 包数、许可与源 HEAD 未变，文件与行数只增不减。

最小复制闭包已落盘到 `internal/basecopy/`：

| 项 | 值 |
| --- | --- |
| 包数 | 69 |
| 非测试 Go 文件 | 146 |
| 行数 | 29,977 |
| 源 HEAD | `cdba73dca5fbff16c9d2415a48546fb34f3073f5` |
| 许可 | Apache-2.0，`internal/basecopy/LICENSE` |
| import 改写 | `github.com/jakylee/hornet-base/internal/` → `github.com/jakylee/hornet-harness-plus/internal/basecopy/` |
| F 修改 | F-10 三个文件：`l2/wire/resume.go`、`l2/wire/auth.go`、`l2/wire/turn.go` |
| 构建 | `go build ./internal/...` 通过 |
| 回归 | `go test ./patches/F-10-hbs9` 通过；patch 可反向校验 |

`hbs/9` 向量已重签：77 批次 / 1108 例，`gen_catalog --check` 通过；全量 `vector_sha256` 已写入 `contract/freeze-baseline.json`，`face_digest` 待 A/B conformance 产物后补。

复制记录见 `internal/basecopy/COPY-RECORDS.json`；F 清单见 `build/fork-manifest.json`。
