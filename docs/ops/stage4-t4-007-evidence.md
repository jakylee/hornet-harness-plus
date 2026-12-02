# 阶段 4 · T-4-007 证据（第一增量）：离线快照、清单与校验

版本：V1.0（2026-12-02）

状态：生效（增量证据；T-4-007 未关闭，G-06 仍 planned）。

范围：备份核心包 `internal/harness/backup` 与 CLI `hornetharness backup`。

依据：规划 §15 阶段 4、§6.5、F-07、G-06；任务卡 `T-4-007`。

责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-02 | L1 | 首版：快照 + `hornet-backup/1` 清单 + Verify + 保留 + 离线 CLI，附端到端演练 |

***

## 1 做了什么

新增 `internal/harness/backup`：

- `Snapshot(src, dst, Options)`：逐文件「先 Sync 再复制」（Windows 上只读句柄 flush 会 Access denied，先按可写打开、拿不到写权限才退回只读并跳过 Sync），目标文件 `fsync` 后刷目录项；
- `Manifest`（`hornet-backup/1`）：文件集合（相对路径 / 尺寸 / `sha256:`）、每个 ndjson 的 `Lines` 与末行摘要 `Head`、`meter_entries`；
- `Verify(dir, m)`：多文件、少文件、尺寸不符、摘要不符都报——这是 IC-07 的判定基础；
- `Prune(root, keep)`：只清理 `backup-*` 子目录，`keep<=0` 当配置错误（"保留 0 份"从来不是有意的运维动作）；
- 目标校验两条硬拒：目标在数据目录内（会把备份复制进自己）、目标在远程盘（复用 `config.IsRemotePath`，与 `--workdir` 同口径）。

CLI 新增 `hornetharness backup --to DIR [--workdir PATH] [--keep N]`。它是**离线**快照：先 `instancelock.Acquire(server.lock)`，拿不到即退出码 4。运行中协调备份（暂停接入 → 排空 → Sync → 快照 → 恢复接入）属下一增量。

## 2 一处判断修正

最初把 audit / sessions / turns 也列成"缺了不发布"。端到端演练时发现：一台刚启动、没跑过回合的 Server 没有 `turns.ndjson`，首次备份会直接失败，而那种失败没有任何运维动作可补救。规划 §15 只把 `cost/meter` 写成硬条件，于是改为：

- **硬条件**：`meters.ndjson` 缺失 → 拒绝发布；
- **其余**：存在就纳入清单，缺失不报错；`Verify` 仍会拦住"清单里有、目录里没有"。

## 3 端到端演练

真实工作目录（`init --server --closure cl-82d6baa780985283`，启动一次生成审计与账本，停止后）：

```
$ hornetharness backup --to <tmp>\out --workdir <tmp>\wd
已发布备份 backup-20261202T102511（4 文件 / 1029 字节 / meter 0 行 / 清单 …\manifest.json）
退出码 0
```

Server 运行中再执行：

```
$ hornetharness backup --to <tmp>\out --workdir <tmp>\wd
hornetharness backup: Server 正在运行（实例锁已被占用：同一工作目录只允许一个同形态实例）；离线备份要求先停止 Server
退出码 4
```

这两条是离线边界的正反两面：能备的时候真的备出来，不能备的时候不假装备了。

## 4 未完成（T-4-007 不关闭，G-06 不转 active）

- 运行中协调：暂停接入 → 排空（超时则放弃本次备份并恢复接入）→ 快照 → readiness 降级与 pending 状态。
- 外部目标 / operator 受控目录的 mTLS 与路径白名单；三份保留已做，新鲜度 SLO 未做。
- 恢复后 RC-02 一致的联调（依赖 T-4-008）。
- `tools/gate/g06_backup` 门禁与 1 GB 量级暂停时长、故障注入证据。

这一条边界是有意写死的：G-03 / G-04 的教训是"声明收窄 + 写明归属"，而不是把只做了一半的东西标成 active。

## 5 复跑结论

`go test ./internal/harness/backup/` 8 个用例全绿（快照与校验、等长篡改、缺文件、多文件、缺 meters 拒绝、缺可选文件照做、目标在源内拒绝、保留策略、checkpoint 行数与末行摘要）。`gofmt` / `go vet` / 全量 `go test ./...` 通过。
