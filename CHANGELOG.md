# 变更日志

版本号跟随阶段出口：每个阶段收口打 `vX.Y.Z` 标签，条目与 `release.json`、git tag 三者一致。
详细设计变更看《项目规划方案》的修订记录，运维动作看 `docs/ops/`。

## [0.3.1] - 2026-12-01

缺陷修复与过程纪律补齐，不改变契约与门禁判据。

- 修复 `app.RunServer` 的 readiness 时序：管理面 listen 早于 `SetReady(true)`，留下 `healthz` 200 / `readyz` 503 的窗口，`G-03` 在 CI 上自阶段 2 起一直为红；改为「业务就绪 → 置真 → listen」，G-03 断言保持单次不轮询。
- `enroll` 在非 Windows 平台设置 bundle 权限失败即拒发（此前静默忽略），并修掉 `staticcheck` 报的 ST1005 / SA9003 / ST1023 / ST1000。
- CI 增 `staticcheck`（非复制区，版本钉死 2024.1.1）、`commit-lint`，单测改为 `-race`。
- 工程规范升 V3.0：状态词表、责任人字段、允许降级清单（§3.4.1）、编码细则（§3.12）、单 Agent / 协作两种运行模式（§7.0）、预检收成 `tools/ci/check.sh`。
- G-00 增三类校验：状态词表、责任人、ops 索引覆盖。

## [0.3.0] - 2026-12-01

阶段 2 出口（契约基线 `hbs/9`）。

- F-04：耐久 outbox（`run_id` / 序号 / 正文分离）、队列驱动常驻回合循环、有界退避、`TypeError` 不自动重放、迟到帧与补尾帧分账。
- F-10：握手期 `min_client_version` 校验，拒绝走 `AUTH_FAILED` + `reason=version`。
- 生命周期：liveness / readiness 分层、只读管理面 `/status`、排空先降 readiness 再停链路、退出码 0/2/3/4。
- 门禁 `G-03` 置 `active`；`G-00`～`G-03` 四门进 CI。

## [0.2.0] - 2026-12-01

阶段 1 出口。

- 单入口 `hornetharness`（`init` / `run` / `status` / `version` / `enroll`），工作目录解析与布局绑定、设备自检与清单原子保存、实例锁（句柄排他 + 实体校验）。
- echo 回合端到端可跑：审计链、会话索引、回合账本、`cost/meter` 落盘。
- F-07：会话索引与账本 `Sync` 失败即断连，压缩走临时文件 + rename + 目录 fsync。
- 门禁 `G-01`（逐字比对、patch 前向重放、向量零 diff、七面 A/B）与 `G-02`（echo、TLS、形态装配、启动顺序）置 `active`。

## [0.1.0] - 2026-12-01

阶段 0 出口。

- 契约基线 `hbs/9` 冻结：77 批次 / 1108 例向量重签，七面 `face_digest` 三方校验。
- `A-01`～`A-07` 接受；复制闭包落盘 `internal/basecopy/`（69 包），F-10 三文件登记。
- 门禁 `G-00` 置 `active`；Windows 锁、Unix 锁（WSL 实机）、设备清单原子保存、1 GB 备份 spike 通过。
