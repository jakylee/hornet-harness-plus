# HornetHarness 项目长期记忆

> 本文件只存稳定结论与指针，不复制契约值、阈值或方案原文。定义见《项目规划方案》与 `docs/standards/engineering.md`。

## 治理

- 设计事实源：`项目规划方案.md` V0.18；过程纪律：`docs/standards/engineering.md` V3.0（入口 `AGENTS.md`）。
- 活文档在 `docs/`（地图 `docs/README.md`）；一次性材料在 `temp-docs/`（不入库）；记忆在 `.workmemory/`。
- 形态术语 Server / Client；复制代码保留上游命名（D-16），G-01 逐字比对，不做机械改名。
- 仓库 `https://github.com/jakylee/hornet-harness-plus`，唯一远程 `origin`，默认分支 `main`；直推为主，禁强推，撤销用 revert。

## 当前状态（2026-12-01）

- 阶段 0、1、2 已出口并关闭；阶段 3 已出口并签署（`docs/ops/stage3-exit-review.md` V1.1 accepted），`T-3-001`～`T-3-011` 已收口；遗留逐条见评审 §3。
- 契约基线 `hbs/9`（派生自 `hbs/8`，F-10）；77 批次 / 1108 例；七面 `face_digest` 三方校验。
- 门禁 G-00～G-05 与 G-12（含 a/b/c）`active`（9/15），G-06～G-11 `planned`；CI 跑七门（含 `g12-extension`）+ `gofmt` + `go vet` + `staticcheck` + `commit-lint` + `-race` 单测 + 构建。
- 教训：本机全绿不等于门禁成立。`g03-lifecycle` 曾在 CI 侧自阶段 2 起一直为红（`app.RunServer` 先 listen 管理面、后置 readiness 的时序窗口），本机因时序不同未暴露；修复顺序为「业务就绪 → 置真 → listen」，G-03 断言保持单次不轮询。见 `docs/ops/implementation-assessment-2026-12-01.md` §9.4。
- 教训：工具版本不同等于判据不同。`2026-12-01` 远程 `staticcheck` 红（`tools/gate/g04_turn` 的 SA5011），本机 PATH 里是 2026.2.2、CI 钉死 2024.1.1，新版本不报这一条；`tools/ci/check.sh` 现已断言版本必须等于 2024.1.1，不符直接失败。
- 教训：本机是 Windows、CI 是 Linux。`fsacl` 曾把平台相关函数同时写进无构建约束文件与 `!windows` 文件，本地全绿而远程七个作业一起编译失败；`check.sh` 现加 `GOOS=linux go build ./...`。另：提交信息 `Refs:` 必须含 `F-/D-/G-/S-/A-` 编号，任务号不算，`check.sh` 也会本地查 HEAD。
- 教训：active 门禁不在 CI 等于没有执行点。`G-12` 三个子判据转 `active` 后曾只跑本地 `check.sh`，2026-12-01 已补 `g12-extension` CI 作业；新增 active 门禁时必须同时落到 CI 与 `check.sh`。
- 教训：一个预算不能有两个时钟。`modelgw` 曾用裸 `http.Client{Timeout: timeout_ms}` + nil Transport，实际继承 DefaultTransport 的 30s 拨号 / 10s TLS；现用 Clone 出的独立 Transport 让拨号与 TLS 都取 `timeout_ms`，响应头只由总预算覆盖。传输失败分类以 `httptrace.WroteRequest` 是否成功回调为未送达证据，超时 reason 用 `net.Error.Timeout()` 兼容 Go 1.22 / 1.27。见 A-02 V1.1（基线修复提交 `26a7918`；`v0.4.2` tag 尚未包含）。
- 教训：父任务关闭必须同步三处（`index.md`、任务卡、评估清单）。`T-4-000` 曾出现 index=`in_progress`、卡=`pending`、评估 §9 全 ✅ 的不一致；子任务 done 不等于父任务 done，关闭时必须列出残余边界。
- D-01～D-19 已由 owner 裁决关闭，后续从 D-20 起；D-04 按三项重估签署（阶段 3 19–25、总计 50–70，下限非承诺）。D-18 已派发照计；D-19 接受 `Quota/UserID` 不入 `Bind` 的已知缺口。
- 实施评判：阶段 0–2 通过；P1（C1–C5）已收口，见 `docs/ops/implementation-assessment-2026-12-01.md` §九。
- 阶段 2 遗留：计数器与 Windows DACL 已随 `T-3-002` 关闭（D-17：用标准库 syscall 设受保护 DACL，不引入 x/sys）；断网重连演练 → G-07（阶段 4）；`TypeError` 门禁化已随 G-04 落地。
- 版本与发布：`0.4.9`（阶段 4 前置 P0/P1 收口）；tag `v0.4.0`～`v0.4.9` 覆盖阶段 3 出口、收口修订与阶段 4 前置修复。
- 本地预检一条命令：`sh tools/ci/check.sh`（`RACE=1` 追加竞态检测）。
- 纪律检查（2026-12-01）：首评 7.0/10，八项补齐集与六项 P2 已全部落地，复评 8.8/10。要点：状态词表按文档类别（规范 §2.3.1）、责任人字段、允许降级清单（§3.4.1）、单 Agent/协作两种模式（§7.0）；G-00 增状态与 ops 登记校验；CI 增 `staticcheck`、`commit-lint`、`-race`；`CHANGELOG`/`release.json`/tag 三件齐。报告见 `docs/ops/discipline-review-2026-12-01.md`。
- 状态唯一出处：`README.md`「当前状态」。入口、规范、ADR 与 ops 文档只引用，不再复写阶段与门禁现状。
- 综合评估（2026-12-01）：8.3/10；唯一 P0 是 §1.5/§20 的真实模型 100 回合未由真实模型证据闭合（阶段 3 报告用 echo、计量 0）。报告 `docs/ops/project-assessment-2026-12-01.md`；处理方式有待 owner 裁决，未代拍。
- 代码设计评估（2026-12-02 V1.1）：7.2/10，报告 `docs/ops/code-design-assessment-2026-12-01.md`。P0 主体为 P0-1（结算失败/崩溃恢复重复调用与计量）、P0-3（spill 包装丢弃 `CtxContextual` 且改动提供方 ID 会破坏计量归因）、P0-4（取消仍计费）；原 P0-2 下放 P1-0，原 P1-3 下放 P2。基线修复提交 `26a7918`；`T-4-000` 已关闭，残余边界见任务卡。

## 任务

- 已完成：`T-0-001`～`T-0-007`、`T-1-001`、`T-2-001`、`T-3-000`～`T-3-011`、`T-4-000`～`T-4-006`（`T-3-003` 为过程纪律补齐）。
- 待启动：阶段 4 正式工作 G-06 / G-07 / G-11，任务卡 `T-4-007`～`T-4-009` 已建。

## 历史增量（压缩）

- 2026-12-01：方案由 V0.4 迭代至 V0.17；统一 Server / Client；新增复制改名、工程规范与工作记忆规范；记忆迁到 `.workmemory/`。
- 阶段 0：A-01～A-07 accepted，`hbs/9` 冻结，复制闭包 69 包（阶段 0 时点 146 文件 / 29,977 行，现为增量后计数）。
- 阶段 1：单入口 CLI、工作目录与实例锁、echo 回合、F-07 持久化；G-01 / G-02 `active`。
- 阶段 2：F-04 耐久队列与常驻循环、F-10 版本门槛、liveness/readiness 与只读 `status`；G-03 `active`。
- 2026-12-01：阶段 3 前收口（C1–C5）；首次核验远程 CI，发现并修复 G-03 的 readiness 时序缺陷。
- 阶段 3 第一增量：模型治理链（准入 → 审批回执 → 预占 → 提供方 → 计量 → 结算 / 退款 / `unknown`）、F-02 准入点与回合级槽位租约、只读对账；G-04 / G-05 `active`。教训：准入钩子不进 `AuthOptions`（同文件挂两个 F 会破坏 G-01 的 patch 重放判据），接口另放新增文件；计量写点必须在结算前，否则 `settled` 先于 `cost/meter` 出现。

## 多 Agent 协作（指针）

- 协议：工程规范 §7；目录说明 `.workmemory/README.md`；索引 `index.md`。
- 共享文件（MEMORY / index / agents / decisions / open-questions）只由 steward 持锁单写，其余 Agent 走 `inbox/` 提案。

## 关键约束（指针）

- 契约基线、形态固定、单一事实链：规划 §1.1、§3.3（金额真值单列 `cost/meter`）。
- 准入点与终态表：规划 §6.2、§6.3；模型治理单真值：§6.5。
- 自洽 / 自修补 / 自对账边界：规划 §7；门禁 G-00～G-12：§14.2（G-12 含 a/b/c）。
- 复制、分叉、自研三区：规划 §4.5、§4.5.1。
