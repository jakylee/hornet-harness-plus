# HornetHarness

版本：V1.5（2026-12-01）

通用 Agent 运行时基座：以统一协议（`hbs/9`）与 Server/Client 语义为内核，在其上叠加薄的产品装配、模型治理、准入、备份恢复、管理面与运维能力；Server 与 Client 是部署时固定的两种形态，全系统使用单一业务事实链，并具备自洽、自修补、自对账能力。

本仓库只放设计与实施。设计事实源是 `项目规划方案.md`，本页只做入口，不定义任何设计。

## 形态

同一个 `hornetharness` 二进制，形态由启动参数决定，运行期不可切换：

| 形态 | 启动方式 | 职责 |
| --- | --- | --- |
| Server | `hornetharness run --server` | 认证、会话、编排、模型、审计、备份发起 |
| Client | `hornetharness run`（缺省） | 出站连接、意图发送、能力执行、结果呈现、本地队列 |

工作目录由 `--workdir` 在启动时解析，缺省 Server 用 `~/.hornetharness/server`、Client 用 `~/.hornetharness/client`；目录与锁由 `init` 或安装器创建，`run` 缺失即拒启。

## 三层结构

| 层 | 内容 | 阶段 | 门禁 | 工期 |
| --- | --- | --- | --- | --- |
| 基线层 | 契约实现与传输基础设施：帧与握手、身份自证、审计单写、持久队列、实例锁、形态装配 | 阶段 0–2 | G-00～G-03 | 15–21 工程日 |
| 拓展层 | 认知能力接线：模型治理、准入、回合编排、工具与上下文、插件运行时、长期记忆、可选 Web 控制台 | 阶段 3 | G-04、G-05、G-12（a/b/c） | 19–25 工程日 |
| 运维层 | 可恢复、可发布、可运维：备份与恢复、自修补与对账、管理面、签名发布、部署资产 | 阶段 4–5 | G-06～G-11 | 16–24 工程日 |

合计 50–70 工程日，是下限，不是承诺：D-04 已于 2026-12-01 按「插件运行时 3–4、长期记忆（含 durable）6–8、Web 控制台 2–3」重估并签署，阶段 3 合计 19–25。

分层纪律：基线层不依赖任何模型能力，去掉模型也要能跑通 echo 链路；拓展层不改变传输契约，只接线不改帧；运维层不引入新协议，只做部署、发布与恢复。

## 阅读顺序

1. `项目规划方案.md` — 唯一设计事实源（L0）：定位、契约基线、架构、链路、门禁、阶段、DoD。
2. `docs/standards/engineering.md` — 文档、编码与工作记忆规范（L1）。
3. `docs/README.md` — 文档地图与阅读顺序。
4. `docs/adr/` — 架构决策记录（L2）；`docs/ops/` — 运维手册（L3）。
5. `.workmemory/MEMORY.md` — 项目长期记忆；`.workmemory/README.md` — 记忆与多 Agent 协作协议。

优先级：《项目规划方案》高于 `docs/standards/engineering.md`，后者高于局部约定。过程规范只约束写法、编码、记忆与提交，不是设计事实源。

## 当前状态

最后核对：2026-12-01。

| 项 | 当前值 | 指针 |
| --- | --- | --- |
| 设计事实源 | `项目规划方案.md` V0.18 | 本仓库根 |
| 工程规范 | `docs/standards/engineering.md` V3.0 | 入口 `AGENTS.md` |
| 契约基线 | `hbs/9`（派生自 `hbs/8`，F-10）；77 批次 / 1108 例；七面 `face_digest` 三方校验 | `contract/`、`docs/adr/A-01-*.md` |
| 版本 | 0.4.9（阶段 4 前置：P0 修复 + 纪律 + 门禁执行点 + 记忆写入/控制台装配 + 插件对齐底座与账本归因） | `CHANGELOG.md`、`release.json`、git tag |
| 阶段进度 | 阶段 0、1、2 已出口并关闭；阶段 3 已出口并签署（`T-3-001`～`T-3-011` 收口；遗留见评审 §3）；阶段 4 前置已收口（`T-4-000 done`），阶段 4 待开工（`T-4-007`～`T-4-009` 已建） | `docs/ops/stage0-exit-review.md`、`stage1-exit-evidence.md`、`stage2-exit-evidence.md`、`stage3-exit-review.md`、`stage3-100turn-report.md` |
| 门禁 | G-00～G-05 与 G-12（含 a/b/c）`active`（9/15 判据），G-06～G-11 `planned` | `build/gate-registry.json` |
| CI | 七门（G-00～G-05、G-12）+ `gofmt`、`go vet`、`staticcheck`、`commit-lint`、`-race` 单测与构建 | `.github/workflows/gates.yml` |
| 本地预检 | `sh tools/ci/check.sh`（`RACE=1` 追加竞态检测） | `tools/ci/check.sh` |
| 决策 | D-01～D-19 已由 owner 裁决关闭，后续从 D-20 起 | 规划 §19、`.workmemory/decisions.md` |
| 实施评判 | 阶段 0–2 通过；阶段 3 出口评审通过并签署，遗留见评审 §3 | `docs/ops/implementation-assessment-2026-12-01.md`、`stage3-exit-review.md` |
| 纪律检查 | 首评 7.0/10，补齐后复评 8.8/10；报告见指针 | `docs/ops/discipline-review-2026-12-01.md` |
| 综合评估 | 2026-12-01 全项目评估 8.3/10；真实模型 100 回合验收缺口与阶段 4 建议 | `docs/ops/project-assessment-2026-12-01.md` |
| 代码设计评估 | 2026-12-02 V1.1 基于代码的设计正确性评估 7.2/10（权重 20/30/15/15/10/10）；A-1～A-7 已关闭，残余边界见 `T-4-000` | `docs/ops/code-design-assessment-2026-12-01.md` |
| 工作记忆 | 结论与任务卡 | `.workmemory/` |

* 阶段 3 已收口：G-12a/b/c 全部 `active`；插件、记忆与 `wiring` 已装配进 Server；Web 控制台包与门禁就绪但未默认启动。证据见 `docs/ops/stage3-exit-review.md`。
* 阶段 3 遗留（带入阶段 4）：`settings.tools.deny` 未实现（非空即拒启）、Web 控制台未接配置入口、插件密钥轮换未做、预算前置视图仅进程内、记忆写入与反思属阶段 4。
* 阶段 2 剩余遗留：管理面计数器与 Windows 显式 DACL 已随 `T-3-002` 关闭；断网重连进程级演练 → G-07（阶段 4）。`TypeError` 门禁化已随 G-04 落地。
* 一次性材料在 `temp-docs/`，不构成事实源，也不入库。

## 许可与来源

仓库的 `LICENSE` 见根目录。设计中的可复制来源有两处：底座 `hornet-base`（上游 `hbs/8` 与全部 `internal/` 包）与参考实现 deepseek-harness（下称 DSH）；复制规则、许可核对与命名保留要求见规划 §4.4、§4.5 与 D-16。Schema 与命名以规划为准：新代码与文档统一用 Server / Client，复制代码保留上游命名（`hubsvc`、`nodeclient`、`hub.go` 等）。
