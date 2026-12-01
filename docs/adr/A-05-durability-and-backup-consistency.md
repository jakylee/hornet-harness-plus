# A-05 索引 / 账本耐久与静默备份一致性

版本：V1.0（2026-12-01）

状态：accepted

签署：owner，2026-12-01。

范围：F-07 的 `Sync` 与错误传播、目录 fsync、静默快照、`hornet-backup/1` manifest、`cost/meter` 入库、保留与恢复校验。不覆盖外部目标传输协议细节与发布签名。

依据：《项目规划方案》§7.1、§7.3、§10、§14.1、§14.2；F-07；G-06、G-07、G-11。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L2 | 首版：Sync 上抛、静默快照、manifest 与恢复校验 |

***

## 1 背景

底座 `sessions.go` 吞掉 `Write` / `Sync` 错误，`ledger.go` 追加不 `Sync`、压缩 rename 后无目录 fsync。备份若在这些前提下执行，会得到"看起来成功、实际缺事实"的快照；恢复后审计链与计费无法对账。本 ADR 把"可写 = 已耐久"和"备份 = 已同步 + 有 manifest"固定下来。

## 2 决策

### 2.1 写链耐久（F-07）

* 审计、会话索引、回合账本、`cost/meter` 的每次持久化必须：写 → `fsync` → （必要时）原子 rename → 目录 `fsync`。
* Windows 不支持目录 fsync（目录句柄 `FlushFileBuffers` 返回 Access denied，2026-12-01 spike 实测）。Windows 上以 `MoveFileEx(MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH)` 完成原子替换并写入元数据，作为平台等价替代；Linux 保留目录 fsync。该差异必须在 G-03 / G-06 判据中显式标注，不得静默跳过。
* 任何 `Write` / `Sync` / `Close` / `Ack` 错误必须返回或显式降级；禁止"只告警后声称成功"。
* 写链未通过 `Sync` 验证时不得进入可写 readiness；liveness 可以绿，readiness 必须失败。
* 索引 / 账本 `Sync` 失败必须阻止备份发布。
* 错误分类沿用工程规范 §3.4；不得用字符串匹配判断类别。

### 2.2 静默快照

```
暂停接入（admission 拒绝新回合，reason=backup_drain）
  → 排空在途回合（有超时）
  → Sync 审计 / 索引 / 账本 / cost/meter
  → 记录 checkpoint（seq / hash）
  → 快照或复制数据文件
  → 生成 backup manifest
  → 原子发布到目标
  → 恢复接入
```

* 排空超时：放弃本次备份，恢复接入，落审计；不得发布半成品。
* 快照期间不得接受新回合；拒绝使用 `CAPABILITY_UNAVAILABLE` + `reason=backup_drain`。
* 备份对象必须包含：审计链、会话索引、回合账本、`cost/meter`、reservation 控制状态、设备清单（按保留期）、配置摘要。
* 备份不含模型密钥明文；密钥托管与恢复按规划 §13 单独校验。

### 2.3 backup manifest（`hornet-backup/1`）

最小字段：

| 字段 | 含义 |
| --- | --- |
| `schema` | 固定 `hornet-backup/1` |
| `created_at` | RFC3339 |
| `mode` | `server` |
| `cell` / `server_id` | 部署标识 |
| `program_version` | `X.Y.Z` |
| `checkpoint` | 审计 `seq` 与 `hash` |
| `files[]` | 路径、大小、`sha256` |
| `roots` | `contract_root` / `composition_root` |
| `counts` | 各账本条目数 |
| `cost_meter_included` | 必须为 true |

* manifest 与文件集合必须一致；缺文件、哈希不符、checkpoint 不符即该备份不得发布。
* 保留三份；清理失败只告警，不删最新。
* staging 与最终目标分离；发布用原子 rename。

### 2.4 恢复

* 真实恢复只在 Server 停止时由 CLI 执行；不通过管理面执行。
* 恢复前校验：manifest schema、文件哈希、审计链 IC-01、checkpoint 一致。
* 未授权恢复、损坏备份一律拒绝，保留现场。
* 恢复后执行 RC-02 计费对账；无未解释差异才算成功。
* 不自动从备份恢复；恢复是 operator 显式动作。

### 2.5 自洽与对账接口

* IC-07：备份与 manifest 一致，失败则备份不得发布。
* RC-04：每次备份后 + 每日对账备份 ↔ manifest ↔ checkpoint。
* RC-02：每小时 + 每次结算抽样，预占账本 ↔ `cost/meter`。
* 对账只输出差异，不写第二事实链；修复走规划 §7.2 的白名单（运维层实施）。

### 2.6 备份暂停与新鲜度

* 备份暂停时长与恢复吞吐在阶段 4 实测；未锁定前只作目标（规划 §8.2）。
* 新鲜度超过 SLO 时 readiness 失败；不自动重试无界。
* 1 GB 数据集的暂停窗口与恢复吞吐由 T-0-007 spike 给首轮数据：本地同卷 1 GiB 复制 9.454 s，108.3 MiB/s，SHA-256 一致；满足当前目标（暂停 ≤60 s、恢复 ≥20 MB/s），阶段 4 仍以真实备份链路实测锁定。

## 3 备选与取舍

| 备选 | 结论 | 理由 |
| --- | --- | --- |
| 保留"只告警"的写错误处理 | 否 | 会产生缺事实的备份与不可判定的审计断点 |
| 在线直接复制数据文件 | 否 | 无 Sync 与 checkpoint，快照内部不一致 |
| 备份只含审计链 | 否 | 恢复后计费与索引无法对账；`cost/meter` 必须入库 |
| 无 manifest 的目录备份 | 否 | 无法判定完整性与篡改 |
| 管理面执行真实恢复 | 否 | 管理面只 loopback，恢复需要 Server 停止与本地校验 |
| 自动从备份恢复 | 否 | 违反 D-14；恢复必须是 operator 显式动作 |

## 4 后果

* 每次写入多一次 `fsync`，回合吞吐下降；这是可恢复性的前置成本。
* 备份窗口内拒绝新回合；暂停时长成为 SLO 指标。
* 恢复流程更慢，但可判定；损坏备份不会污染生产目录。
* `cost/meter` 与 reservation 同时入库，恢复后 RC-02 才能无未解释差异。

## 5 验证

| 门禁 / 测试 | 判据 |
| --- | --- |
| G-06 | Sync 失败阻止发布；排空超时；manifest；外部目标；保留；`cost/meter` 入库；恢复后 RC-02 一致 |
| G-07 | Server 重启；备份校验；Client 重放；单 Server 约束 |
| G-11 | IC-07 可判定；RC-02 / RC-04 输出差异；白名单修补有计划 |
| 故障注入 | 磁盘满、`fsync` 失败、传输中断、manifest 篡改、目标强杀 |
| 1 GB spike | 暂停窗口与恢复吞吐首轮数据可复现 |

## 6 回滚

* 回退 F-07 会重新引入"写成功但未耐久"的风险；相关门禁降为 `skeleton`，不得发布。
* 已发布备份不删除、不改写；损坏备份只隔离并告警。
* 恢复失败保留现场，允许 operator 用上一份完整备份重试。

## 7 关联

* 分叉：F-07。
* 决策：D-05、D-14。
* 门禁：G-06、G-07、G-11。
* 章节：《项目规划方案》§7.1、§7.3、§10、§14.1、§14.2。
* 其他 ADR：A-02（reservation 与计量）、A-04（退出与锁）、A-06（复制边界）。
