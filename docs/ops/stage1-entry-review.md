# 阶段 0 出口确认与阶段 1 准入确认

版本：V1.0（2026-12-01）

状态：accepted（owner 2026-12-01 确认）

范围：对阶段 0 出口评审的复核结论、阶段 1 的准入条件与实施起点。设计事实以《项目规划方案》§15 为准，本文只记录确认动作与复核证据，不复写设计口径。
责任人：jakylee

## 1. 阶段 0 出口确认

依据 `docs/ops/stage0-exit-review.md` 版本 V1.1（D-04 已由 owner 于 2026-12-01 签署），执行复核，四项独立命令在确认时点的结果：

| 复核项 | 命令 | 结果 |
| --- | --- | --- |
| 文档门禁 | `go run ./tools/gate/g00_docs` | PASS（版本头、禁词、表格、ADR 登记、registry、代码引用） |
| 契约门禁 | `go run ./tools/gate/g01_contract` | PASS（未登记文件逐字一致、F 清单完整、向量零 diff、差异清单三项） |
| 编译 | `go build ./...` | 通过，退出码 0 |
| 契约基线 | `contract/freeze-baseline.json` | `hbs/9` 冻结，`face_digest_status: pending_conformance` |

结论：**阶段 0 确认关闭**。七项出口条件均为「通过」，其中：
- 第 7 项（D-04 重估）已按插件运行时 3–4、长期记忆（含 durable）6–8、Web 控制台 2–3 签署，阶段 3 合计 19–25，总计 50–70 工程日；
- 工期签署只解除「不得对外承诺」的限制，不构成交付承诺，仍受各阶段出口条件约束。

遗留两项按既定归属处理，不阻塞关闭：
1. `face_digest` 仍 `pending_conformance`——依赖 A/B conformance 产物（上游 `dist/conformance` 下已有 `A.json` / `B.json` 形态样本），归属 G-01 在阶段 1 完成；
2. G-01 的「已登记 fork-manifest 与 patch 可重放」与 CI 接入未完成，按规划 §14.2 属阶段 1 判据。

## 2. 阶段 1 准入确认

准入条件（逐条判定）：

| # | 准入条件 | 判定 | 依据 |
| --- | --- | --- | --- |
| 1 | 阶段 0 出口关闭 | 满足 | 本文 §1 |
| 2 | 契约基线 `hbs/9` 冻结且向量可用 | 满足 | `contract/vectors/`、`contract/freeze-baseline.json` |
| 3 | 复制闭包落盘且可编译 | 满足 | `internal/basecopy/` 69 包 / 146 文件 / 29,977 行 |
| 4 | 门禁底座可跑 | 满足 | G-00 `active`；G-01 `skeleton` 但已可跑绿 |
| 5 | 工作目录、锁、设备清单方案有实测依据 | 满足 | A-04 / A-05 与阶段 0 spike |
| 6 | 令牌与凭据不落仓库 | 满足 | 仓库无密钥文件；`run` 侧凭据只从工作目录读 |

结论：**阶段 1 确认准入**，自本文件提交起进入阶段 1 实施。

阶段 1 的范围以规划 §15 为准，本次实施按以下顺序推进，每步完成后跑门禁再进下一步：

1. `cmd/hornetharness` 单入口：`init`、`run`（缺省 Client）、`run --server`、`--workdir`；
2. 工作目录解析与形态一致性校验、`init` 建目录与锁文件、`run` 缺目录/缺锁拒启；
3. F-01 启动顺序：参数与配置 → 布局校验 → 设备自检与清单原子保存 → 实例锁 → 打开写链 → 装配 → 监听；
4. 真实 echo 回合：Server 侧 `hubsvc` + Client 侧 `nodeclient`，`turn/intent` 与 `turn/result` 可对账；
5. F-07 错误传播与 Sync：审计、`sessions.ndjson`、`TurnLedger` 落盘；Sync 失败阻止可写 readiness；
6. G-01 补齐：patch 前向重放、`face_digest` 的 A/B conformance、CI 接入；
7. G-02 门禁：真实 echo 回合、审计落盘、启动顺序、形态装配、Client 不初始化 Server 侧组件。

阶段 1 出口按规划 §15 原样执行，不在本文放宽。判绿口径不变：任一门禁不得以「跳过」代替判定。

## 3. 明确不做

- 不在阶段 1 引入阶段 2 的耐久队列、重连、取消与 `min_client_version` 拒绝；
- 不实现管理面、备份恢复、签名发布（阶段 4–5）；
- 不为未来插件、选举、多 cell 建空壳包（规划 §5.3 原则）。

## 4. 变更记录

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L3 | 首版：阶段 0 复核结论、阶段 1 准入判定与实施顺序 |
