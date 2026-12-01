# 生命周期、实例锁与轮换

版本：V1.0（2026-12-01）

状态：草案。

范围：Server / Client 的启停、排空、退出码、实例锁排障、管理面探活口径，以及 Server 身份与设备 bundle 的轮换步骤。

依据：《项目规划方案》§5.5、§5.6、§13.4、§14.2；`docs/standards/engineering.md` §2.2。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L1 | 首版：启停与排空、退出码表、锁排障、管理面口径、身份与 bundle 轮换 |

***

## 1 启停与排空

| 动作 | 命令 | 判据 |
| --- | --- | --- |
| 建布局 | `hornetharness init --server --workdir <dir> --closure <closure_id> --repo <repo>` | 退出码 0，`<dir>` 下出现 `server.lock`、`config.json`、`data/`、`keys/` |
| 起 Server | `hornetharness run --server --workdir <dir>` | 先打印 `自检通过，清单 …` 与 `实例锁 …`，再打印监听地址；管理面启用时多一行 `admin <addr>` |
| 起 Client（单回合） | `hornetharness run --workdir <dir> --text "<正文>"` | 一个回合后自行退出，退出码 0 |
| 起 Client（常驻） | `hornetharness run --workdir <dir> --durable` | 持续消费 outbox，收到中断信号后 15s 内收工 |
| 优雅停止 | `SIGINT`（Ctrl-C）或 `SIGTERM` | 进程先降 readiness、再做完手上回合、关闭写链，最后释放实例锁 |

排空顺序不可换：**先降 readiness → 再停接活 → 再落盘收尾 → 最后释放锁**。反过来会出现「锁已释放、写线程还在」——下一个实例拿到锁后与前一进程同写一个数据目录，这是唯一会把审计链写坏的场景。

## 2 退出码表

| 码 | 含义 | 常见原因 | 处置 |
| --- | --- | --- | --- |
| 0 | 正常结束 | — | — |
| 2 | 用法错误 | 参数缺失、未知子命令 | 看 `hornetharness help` |
| 3 | 拒启 | 工作目录不存在、缺锁文件、形态与布局不一致、配置非法（含 `admin_listen` 非回环）、身份缺失 | 按 stderr 提示修布局或配置；`run` 不会替你建目录 |
| 4 | 已有实例在跑 | 同一工作目录的第二实例 | 先确认第一个实例是活的（见 §4），再决定是否停掉 |

`run` 不创建目录、不建锁文件、不改形态。布局只能由 `init` 建立，形态一旦落盘即绑定。

## 3 实例锁

* 锁文件：Server 为 `<dir>/server.lock`，Client 为 `<dir>/client.lock`，由 `init` 预建，权限 0600。
* 排他方式：Windows 用独占句柄（占用期间删除会被系统拒绝）；Unix 用文件锁 + 实体校验（占用期间被 unlink 或替换，`Verify` 报错并拒启）。
* 判据：**锁通过实体校验**才算拿到，不满足「文件存在即通行」。手工 `echo > server.lock` 覆盖会让下一个实例直接拒启，这是预期行为。

排障：

| 现象 | 判断 | 处置 |
| --- | --- | --- |
| 退出码 4 | 另一实例持锁且存活 | `hornetharness status --server --workdir <dir>` 看形态与工作目录；确认后停掉旧实例 |
| 退出码 4 但找不到进程 | 旧进程异常退出留下句柄（Windows 重启后的残留） | 占位进程消失后锁自动失效；仍拒启则检查是否有 supervisor 在反复拉起 |
| 退出码 3 提示「锁文件不存在」 | 布局被删或被移动 | 重新 `init` 同一目录（不会覆盖已有 `config.json`），或从备份恢复整个工作目录 |
| 退出码 3 提示「布局与启动形态不一致」 | 同一目录先当过另一形态 | 换目录：形态固定，不支持运行期切换 |

## 4 管理面探活口径

管理面只在配置里显式写了 `server.admin_listen` 时启用，且**只允许回环地址**（`127.0.0.1`、`[::1]`、`localhost`）；写成 `0.0.0.0` 或内网 IP 一律拒启。

| 端点 | 含义 | 该拿它做什么 |
| --- | --- | --- |
| `GET /healthz` | liveness：进程还活着 | 决定「要不要杀掉重启」。排空期仍返回 200 |
| `GET /readyz` | readiness：能不能接新活 | 决定「要不要继续发流量」。一旦开始排空立刻 503 |
| `GET /status` | 只读快照（版本、闭包 id、hub 指纹、ready、draining、uptime） | 排障与巡检。写方法一律 405 |

不要把 `/healthy` 当 readiness 用：那会在排空期继续把新连接打到正在收尾的进程上。反之也不要把 `/readyz` 当 liveness 用，否则每次优雅重启都会被 supervisor 判成卡死。

## 5 轮换

### 5.1 前置检查

1. 备份整个 Server 工作目录（`data/`、`keys/`、`config.json`）。
2. 确认当前没有进行中的回合：`GET /readyz` 应 200 且 `GET /status` 的 `turns` 稳定。
3. 记下当前 `hub_fp`（`GET /status` 的 `hub_fp` 字段），轮换后要与客户端侧对账。

### 5.2 Server 身份轮换

1. 停 Server（SIGTERM，等它自行退出，不要强杀）。
2. 移走旧身份：`mv <dir>/keys/hub.ed25519 <dir>/keys/hub.ed25519.old`。
3. 起 Server：`hornetharness run --server --workdir <dir>`，进程会重建身份并打印新的 hub 指纹。
4. 用新指纹给每台设备重新签发 bundle（§5.3）。旧 bundle 全部失效——这是身份轮换的定义，不是故障。
5. 观察 24h：`data/audit.ndjson` 里 `handshake/refused` 应只在未更新的设备上出现。

回滚：停 Server，把 `hub.ed25519.old` 改回 `hub.ed25519`，重新起进程，`hub_fp` 应回到 §5.1 记下的值。

### 5.3 设备 bundle 轮换

1. Server 侧：`hornetharness enroll --name <device> --workdir <server_dir> --client-workdir <client_dir>`。
2. 客户端 `config.json` 的 `bundle_path` 指向新 bundle，`hub_addr` / `hub_fp` 与 §5.2 的新值一致。
3. 客户端 `run` 一次，确认审计里出现 `session/authenticated` 且 `run_id` 未变（同一次运行内重连不换 `run_id`）。

回滚：把 `bundle_path` 指回旧 bundle 文件；旧 bundle 只有在上游 Server 身份未变时才仍有效。

### 5.4 闭包（closure）轮换

闭包 id 变更等同于改变被测对象，不是热操作：

1. 用新闭包 id 重新 `init` 到**新目录**，不要原地改 `closure_id`。
2. 在新目录跑 `go run ./tools/gate/g02_slice` 与 `go run ./tools/gate/g03_lifecycle`，两条都绿再切流量。
3. 切换时先停旧实例、再起新实例，避免两个闭包同时对外。

## 6 禁止操作

* 不要手工编辑 `server.lock` / `client.lock` 的内容。
* 不要在实例运行期间删除或替换锁文件「试探」它是否还活着——先看 `/healthz`。
* 不要把管理面绑到非回环地址再靠防火墙挡；配置层会直接拒启。
* 不要在运行期改 `closure_id` 或数据路径；配置与工作目录不一致时一律拒启。
