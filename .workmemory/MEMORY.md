# HornetHarness 项目长期记忆

> 本文件只存稳定结论与指针，不复制契约值、阈值或方案原文。定义见《项目规划方案》与 `docs/standards/engineering.md`。

## 治理

- 设计事实源：`项目规划方案.md`（当前 V0.17）。
- 工程规范：`docs/standards/engineering.md`（V2.7）；入口 `AGENTS.md`。
- 活文档目录：`docs/`（地图 `docs/README.md`）；一次性材料：`temp-docs/`。
- 形态术语：Server / Client；上游代码标识保留原名（D-16），复制代码不做机械改名。
- 仓库：https://github.com/jakylee/hornet-harness-plus（唯一远程 `origin`，默认分支 `main`）。
- 推送模式：直推 `main` 为主（2026-12-01 裁决）；分支与 PR 用于架构性重写、需评审记录的设计变更与协作者贡献；禁强推，撤销用 revert。
- 记忆位置：`.workmemory/`；日志 append-only，长期结论进本文件。

## 当前状态

- 方案 V0.17（2026-12-01）：阶段 0 出口签署，D-04 按插件、记忆（含 durable）、Web 三项重估。
- 契约基线 `hbs/9`；上游 `hbs/8` 仅作复制来源与对照（D-12、F-10）。`hbs/9` 冻结清单由阶段 0 的 A-01 一次性产出，冻结前 G-01 分两步判定。
- 长期记忆：复用 `memory*` 治理端口与 `factsink` / `audit` / `spill`；durable 后端为新增实现（底座 `memorysession` 只有进程内后端），不引入第二套身份或召回协议（S-12、G-12c）。
- 平台：Windows Server 优先；部署资产含 Windows 服务（SCM）与 `hornetctl` 服务管理（D-06、S-05）。
- 复制区不含 `cmd/`：单入口 `cmd/hornetharness` 由 S-01 重写（D-16）。
- D-01～D-16 已由 owner 裁决关闭，结论见 `decisions.md` 与规划 §19；后续决策从 D-17 起。
- D-04 已由 owner 于 2026-12-01 签署：插件运行时 3–4、长期记忆（含 durable）6–8、Web 控制台 2–3；阶段 3 合计 19–25；总计 50–70 工程日，仍为下限、非承诺。
- 阶段 0 已出口（2026-12-01，评审见 `docs/ops/stage0-exit-review.md`）：A-01～A-07 accepted；`hbs/9` 冻结（77 批次 / 1108 例）；`internal/basecopy/` 69 包 / 146 文件 / 29,977 行，F-10 已登记；Windows 锁、Unix 锁（WSL 实机）、设备清单原子保存、1 GB 备份 spike 通过；G-00 `active` 且跑绿，G-01 `skeleton`（patch 前向重放与 `face_digest` 待阶段 1/conformance）。下一步：阶段 1 Walking Skeleton。
- 阶段 1 已关闭（owner 签署 2026-12-01，`docs/ops/stage1-exit-evidence.md` V1.3）：九条出口条件全部通过（含 CLI 二进制 echo、Client 无监听运行期断言、写链失败不监听）；G-00/G-01/G-02 `active`；CI 三门接入。
- 阶段 2 第一增量（2026-12-01）：`internal/harness/clientrt` 耐久 outbox 落地（`run.json` 的 `run_id`/`next_seq`、`entries/` 摘要与状态、`bodies/` 正文；写入 fsync+rename；正文先写、条目后写；恢复期标 `body_missing` 不可重放；满队列拒新不淘汰；`Ack` 先删盘后删内存）。`status` 改为只读快照。任务卡 `.workmemory/tasks/T-2-001.md`。
- 阶段 2 第三、四、五增量（2026-12-01）：F-04 三条收口（`TypeError` → 盘上 `no_auto_replay` 不自动重放、旧连接迟到帧分账、`intent_id` 与正文由 `Source` 供给）；F-10 `min_client_version` 握手期校验（`wire/version.go` + ADR-01 §2.6 插入点）；生命周期收口——`internal/harness/health` 提供 liveness/readiness 分层与只读 `status`（写方法 405），`app.RunServer` 排空先降 readiness 再停链路，配置层强制 `admin_listen` 回环；G-03 `tools/gate/g03_lifecycle` 置 `active` 并接 CI（4 active / 11 planned）；运维文档 `docs/ops/lifecycle-and-locks.md`，出口证据 `docs/ops/stage2-exit-evidence.md`（V1.1 accepted，owner 签署 2026-12-01）。阶段 2 关闭；G-00～G-03 四门 `active`，CI 四门接入；移交阶段 3 的遗留见该文件第四节。
- 阶段 2 第二增量（2026-12-01）：F-04 结构分叉落地。新增 `nodeclient.Source`（Next/Acked）与 `Options.Source/Stop/RunID/RetryDelay`；`sendNext` 由源供给 intent_id 与正文并自留 `sentTexts`，四处出队收口到 `ackTurn`；常驻模式按 `sourcePoll` 轮询队列且区分轮询超时与心跳失联；`ErrSourceStopped` 走正常返回；重连尝试不设实际上限、退避由 `clientrt.Backoff`（500ms→30s，向下抖动）注入。`clientrt.RunNode` 为唯一入口（一次进程只调一次 `Run`），CLI 增 `run --durable`。分叉登记 `patches/F-04-durable-source/`，G-01 full 重放 PASS；G-02 增「F-04 持久队列常驻」断言并跑绿。

## 多 Agent 协作（指针）

- 协议：工程规范 §7；目录说明 `.workmemory/README.md`。
- 任务卡 `tasks/<task-id>.md`；交接 `handoffs/<task-id>.md`；提案 `inbox/`；锁 `locks/`。
- 共享文件（MEMORY/index/agents/decisions/open-questions）只由 steward 持锁单写。

## 关键约束（指针）

- 契约基线、形态固定、单一业务事实链：规划 §1.1、§3.3（`hbs/9`；金额真值单列 `cost/meter`）。
- 准入点与终态表：规划 §6.2、§6.3。
- 模型治理单真值：规划 §6.5。
- 自洽 / 自修补 / 自对账边界：规划 §7。
- 门禁 G-00～G-12：规划 §14.2（G-12 内含 G-12a/b/c 三个子判据）。
- 复制、分叉、自研三区与改名：规划 §4.5、§4.5.1。
- 备份对象与身份口径：规划 §10.1、§5.5、§13（备份含 `cost/meter`；Client 不持证书；版本走 `hbs/9` 的 hello `app_version`）。
- 阶段 1 第一增量（2026-12-01）：单入口 CLI（init/run/status/version，--server 与 --hub 同义）、工作目录解析与布局绑定、设备自检与清单、实例锁（句柄排他 + 实体校验）落地。任务卡 .workmemory/tasks/T-1-001.md。
- 阶段 1 第二增量（2026-12-01）：echo 回合接线（Server 按 §6.1 装配、Client 一问一答、`enroll` 签发 bundle），实跑 `echo:hello echo` 并落审计/会话/回合账本；G-02 门禁跑绿并置 `active`。
- 阶段 1 第三增量（2026-12-01）：F-07 落地（会话索引 Append 返回错误并由 contract.go fail-closed、账本追加 Sync、压缩走「临时文件 fsync → rename → 目录 fsync」，Windows 目录 fsync 按 A-05 降级）；登记 F-07 分叉与 patch.diff。G-01 补齐 patch 前向重放、七面 `face_digest` 三方校验（A/B 产物入库 `contract/conformance/`）与 CI 接入，置 `active`。
