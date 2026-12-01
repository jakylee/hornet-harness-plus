# 阶段 0 出口评审

版本：V1.1（2026-12-01）

状态：accepted（owner 2026-12-01 签署）（2026-12-01）

范围：阶段 0 七项出口条件的结论、证据指针、D-04 重估签署值、G-00/G-01 状态与移交阶段 1 事项。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L3 | 首版：阶段 0 七项出口条件与证据指针 |
| R2 | 2026-12-01 | L3 | D-04 签署值、G-00 active / G-01 skeleton、Unix 锁与 Windows 服务清单回填 |

本文件逐条对照《项目规划方案》§15 阶段 0 出口条件给出结论与证据指针，作为阶段 1 的准入凭证。结论只写「通过 / 有条件通过 / 未通过」，证据一律指向仓库内可复现的代码或日志入口，不复制结论正文。

## 1. 结论汇总

| # | 出口条件 | 结论 | 证据指针 |
| --- | --- | --- | --- |
| 1 | 握手可复现日志 | 通过 | `tools/spike/handshake/run.ps1` |
| 2 | Unix 锁删除 / 替换测试 | 通过 | `tools/spike/unixlock/`，WSL `Ubuntu-22.04` 实机运行 |
| 3 | Windows 锁可行性结论 | 通过（结论可用） | `tools/spike/winlock/` |
| 4 | 设备清单原子保存且失败拒启 | 通过 | `tools/spike/inventory/` |
| 5 | 备份暂停与恢复吞吐首轮数据 | 通过 | `tools/spike/backup/` |
| 6 | 闭包规模报告 | 通过 | `docs/ops/stage0-closure-report.md` |
| 7 | owner 重估 D-04 并确认 §1.4 与 §19 | 通过（owner 2026-12-01 签署） | 本文 §3 |

阶段 0 判定为**出口完成**：七项证据齐备，D-04 已签署；签字前不得对外承诺已解除。

## 2. 逐条证据

### 2.1 握手可复现日志

`tools/spike/handshake/run.ps1` 一次运行产出三段日志，落盘 `%TEMP%\hornet-handshake-<时间戳>.log`：

1. 上游 `hornet-base` 的 `internal/l1/handshake`、`internal/l2/wire` 测试，作为 `hbs/8` 对照基线，不修改上游；
2. 本项目复制闭包 `internal/basecopy/...` 的构建，证明复制后可编译；
3. `patches/F-10-hbs9` 的差异回归，覆盖 `ProtoVersion` 升版、hello 携带 `app_version`、错误帧 `reason` 可选三项；`min_client_version` 握手拒绝属阶段 2，尚未实现。

实跑结果：上游通过；basecopy 构建通过；F-10 三项回归通过。

对第 2 段的口径必须写清：复制闭包**不含测试文件**，因此这一段只证明编译与结构一致，不证明行为一致。行为一致性的判定归 G-01（逐字零 diff + 已登记分叉可重放），与 `face_digest` 同一依赖链。此处不作过度声明。

### 2.2 Unix 锁删除 / 替换测试

交叉编译 `GOOS=linux GOARCH=amd64` 后在 WSL `Ubuntu-22.04` 实机执行，四项断言全过：

- 首实例取排他锁成功；
- 第二实例被拒，错误为 `resource temporarily unavailable`；
- 持锁期间文件被重命名成功——Unix 允许重命名已打开文件，锁不因路径变化而释放；
- 因此实体校验（fd 的 dev/ino 与路径的 dev/ino 比对）能识别替换后的不同对象；实测两边的 dev/ino 不一致。

结论写入实现约束：Unix 下实例唯一性**必须**依赖 dev/ino 实体校验，不能只依赖路径锁。

### 2.3 Windows 锁可行性结论

结论是「可用」，且给出了两条与设计假设不同的实测事实：

- 第二实例失败错误码为 `errno 32`（共享冲突），不是 Unix 风格的 `EAGAIN`；
- 持锁期间删除与重命名均被拒；卷序列号与文件索引可读；替换后文件索引变化可被识别。

### 2.4 设备清单原子保存且失败拒启

实测发现 Windows 上目录 fsync 不可用（`FlushFileBuffers` 对目录句柄返 `Access denied`），A-05 已回填为 `MoveFileEx(MOVEFILE_WRITE_THROUGH)` 方案。

阶段 0 已覆盖：临时文件 → fsync → 原子 rename、损坏清单拒解析、缺失目录写入拒启；服务账户 / ACL 拒写场景用 `icacls /deny` 实测通过（`file_fsync`、`atomic_rename`、`final_exists` 均被拒，`-expect-fail` 判定通过）。观察项：该场景下 `movefile_write_through` 仍判通过（源缺失被当作不适用），转 G-03 改为源缺失即失败。

### 2.5 备份暂停与恢复吞吐首轮数据

1 GB 数据集：9.454 s、108.3 MiB/s、SHA-256 前后一致。数据只作量级参考，不构成性能承诺（D-04 重估前不对外承诺）。

### 2.6 闭包规模报告

`docs/ops/stage0-closure-report.md` 已给出方法与结果：69 包 / 146 文件 / 29,977 行，源 HEAD `cdba73dca5fbff16c9d2415a48546fb34f3073f5`，许可 Apache-2.0，import 由 `github.com/jakylee/hornet-base/internal/` 改写为 `github.com/jakylee/hornet-harness-plus/internal/basecopy/`，F-10 改动面三文件 `l2/wire/resume.go`、`l2/wire/auth.go`、`l2/wire/turn.go`。

### 2.7 门禁底座

阶段 0 的两道门禁落地状态：

- G-00 `docs`：`tools/gate/g00_docs` 实现版本头、术语禁词、表格列数、ADR 登记、gate registry 自洽、代码引用路径/行号与 `temp-docs` 引用六类检查；本地通过，并由 `.github/workflows/g00-docs.yml` 在推送与 PR 上运行，registry 状态置 `active`。
- G-01 `contract`：`tools/gate/g01_contract` 已实现未登记文件逐字一致、F 清单完整、向量零 diff、差异清单三项检查；维持 `skeleton`，patch 前向重放与 CI 接入属阶段 1。

G-00 的代码引用检查在本地优先读快照源；源不可用时读 `build/ref-snapshot.json`。快照缺失或引用不在快照内即失败，不以「跳过」判绿。

### 2.8 Windows 服务落地清单

`docs/ops/windows-service.md` 已列出 SCM 服务、`hornetctl` / `hornetharness service` 管理、安装 / 启动 / 状态 / 停止 / 卸载 / 升级、账户与 ACL、事件日志与验收命令。实现属阶段 5，阶段 0 交付清单与决策边界。

## 3. D-04 重估：owner 已签署

| 分项 | 范围 | 工程日 |
| --- | --- | --- |
| 插件运行时 | 构建期固定顺序、签名、生命周期、`pluginledger`、动态加入拒绝 | 3–4 |
| 长期记忆（含 durable 后端） | `memory*` 接线、scope、截断 / spill、保留 / forget 为 2–3；durable 后端与重启为 4–5 | 6–8 |
| Web 控制台 | loopback + token + Origin、管理面代理、Client intent 转发 | 2–3 |
| 三项小计 | — | 11–15 |
| 阶段 3 其余 | `modelgw`、准入、审批 / 预占、工具 / 上下文、对账 | 8–10 |
| 阶段 3 合计 | — | 19–25 |

基线层 15–21、运维层 16–24 不变；总计 50–70 工程日。该值是规划下限，不是对外承诺；原 41–60 下限被本记录取代。owner 于 2026-12-01 签署，规划 §15 与 §19 已同步。

## 4. 移交阶段 1 的三件事

1. `face_digest` 仍为 `pending_conformance`：需 A/B conformance 产物，属 G-01 的判定输入，不在阶段 0 补齐，不得以估算值填充。
2. G-01 需把「复制闭包无测试」这一事实写进判定口径：零 diff 证明同源，行为一致性靠 F-10 回归与后续 props 测试，二者不可互相替代。
3. G-03 需吸收 §2.4 的观察项：`movefile_write_through` 在源缺失时必须判失败。
