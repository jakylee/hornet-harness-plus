# Windows 服务（SCM）与 `hornetctl` 服务管理落地清单

版本：V0.1（2026-12-01）

状态：草案（阶段 0 交付清单；实现属阶段 5）

范围：Windows Server 上以 SCM 服务运行 Server、`hornetharness service` 管理命令、安装 / 升级 / 回滚 / 卸载、账户与 ACL、事件日志与验收。不覆盖 Linux systemd 与容器。

依据：《项目规划方案》§1.2、§5.5、§11.3、§15、§19（D-17）；S-05、S-01。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L3 | 首版：SCM 服务定义、命令面、安装与验收清单 |
| R2 | 2026-12-01 | L3 | 补第 4.1 节：工作目录与锁文件的显式 DACL（D-17，T-3-002 落地） |

***

## 1 决策与边界

* Windows Server 是首要平台目标（D-06）；交付物必须是 **SCM 服务**，不能只依赖计划任务。
* 底座 `deploy/windows/install-service.ps1` 使用「计划任务 + 监督进程」，原因是底座不想引入 SCM 协议依赖；本项目按规划要求改为 SCM，计划任务只作诊断备选。
* 单入口仍是 `hornetharness`（规划 §1.2）。服务管理命令放在 `hornetharness service ...`；`hornetctl` 是否保留为别名由 S-01 决定，**不得新增第二个二进制**。
* `service run` 保留前台常驻语义，供调试与容器使用；SCM 宿主在 Windows 上调用同一实现。
* 服务只负责拉起 Server 形态；Client 形态不注册为 Windows 服务。

## 2 服务定义

| 项 | 值 |
| --- | --- |
| 服务名 | `HornetHarnessServer` |
| 显示名 | `HornetHarness Server` |
| 描述 | HornetHarness Server（SCM 托管） |
| 可执行 | `<install>\hornetharness.exe` |
| 启动参数 | `service run --server --workdir <workdir>` |
| 启动类型 | 自动（延迟启动） |
| 账户 | 默认 `LocalSystem`；支持专用服务账户，需显式配置 |
| 依赖 | `Tcpip` |
| 控制 | `Stop` / `Shutdown` → 停止接入 → 排空 → 退出；超时返回非 0 |
| 恢复 | 第一次 / 第二次失败重启，后续失败重启；重置周期 1 天 |
| 日志 | Windows 事件日志源 `HornetHarness`，同时写 `<workdir>/logs` |

工作目录与锁按 §5.5：安装器创建目录与 `server.lock`；service 部署目录由管理员管理、锁 `0660`；运行账户只获得所需读写权限。

## 3 命令面

```powershell
# 安装并注册服务（管理员）
hornetharness service install --server --workdir <workdir>

# 启动 / 停止 / 状态 / 卸载
hornetharness service start   --workdir <workdir>
hornetharness service stop    --workdir <workdir>
hornetharness service status  --workdir <workdir>
hornetharness service uninstall --workdir <workdir> [--keep-data]

# 诊断：前台运行，不注册 SCM
hornetharness service run --server --workdir <workdir>
```

要求：

* `install` 幂等；已存在时只校验配置并提示。
* `stop` 等待排空；超时返回非 0 并保留现场，不删除锁文件。
* `status` 输出 `state=running|stopped|stale`、服务状态、PID、release、workdir。
* `uninstall` 默认保留数据目录；`--keep-data=false` 才提示删除。

## 4 安装器检查清单

- [ ] 创建 `<workdir>`、`server.lock`、`logs`、`backup_staging`，权限符合 user / service 模型。
- [ ] 校验 `hornetharness.exe` 哈希与版本。
- [ ] 创建 SCM 服务、描述、依赖与恢复策略。
- [ ] 创建事件日志源 `HornetHarness`。
- [ ] 配置防火墙入站规则（仅 `listen` 端口，按部署决定）。
- [ ] 写入服务账户对 `<workdir>` 的最小 ACL。
- [ ] 启动服务并等待 readiness；失败时回滚注册。

### 4.1 工作目录与锁文件的显式 DACL（已落地，D-17）

`hornetharness init` 在 Windows 上会给工作目录、各子目录（`data` / `keys` / `logs` / `device\inventory` / `outbox`）与锁文件设置**受保护的显式 DACL**：

| 主体 | 权限 | 继承 |
| --- | --- | --- |
| 当前运行账户（建目录的身份） | 完全控制 | 目录：`OI`/`CI`；文件：不设 |
| `NT AUTHORITY\SYSTEM`（`S-1-5-18`） | 完全控制 | 同上 |
| `BUILTIN\Administrators`（`S-1-5-32-544`） | 完全控制 | 同上 |

其余主体一律不给，并且**切断继承**（父目录的 ACE 不再进来）。原因：`os.Chmod` 在 Windows 只翻只读属性，`0700`/`0600` 落不到 ACL 上，实际生效的往往是父目录继承来的 ACE（`C:\ProgramData`、用户目录各不相同）。

操作步骤：

```powershell
# 1) 建目录 + 加固（幂等：老目录就地补上显式 DACL）
hornetharness init --server --workdir <workdir> --repo <repo> --closure <closure-id>

# 2) 复核：三条 ACE 且不带 (I)（(I) 表示仍是从父级继承来的）
icacls <workdir>\server.lock
icacls <workdir>\data
```

判据（与 `G-03` 的 init 断言一致）：锁文件与 `data` 目录的 ACE 集恰为上述三个主体、标记为受保护；之后在 `data` 下新建的文件应显示 `(I)`（继承自目录），说明继承位仍然有效。

注意：

* 加固失败即 `init` 失败——权限没落实就不交出目录。
* 服务账户部署时，应由**服务账户自己**执行 `init`（或用 `icacls` 追加该账户 ACL 后再启动）；由管理员代建目录会让「当前运行账户」那一条落在错误的身份上。阶段 5 的安装器会按这一条实现（§7 待定项 2）。

## 5 升级与回滚

* 服务定义指向稳定入口，不指向具体 release 目录；入口读取 `<root>/current` 指针后拉起实例。
* 升级：停服务 → 安装新 release → 切换指针 → 启动服务 → readiness 校验。
* 回滚：停服务 → 指针切回上一 release → 启动 → 校验；服务定义不变。
* 升级失败不得删除旧 release；`.old` 占用按 G-08 处理。

## 6 验收清单（阶段 5）

- [ ] `service install` 后 `Get-Service HornetHarnessServer` 为 `Running`。
- [ ] `service status` 返回 `state=running` 与正确 workdir。
- [ ] `service stop` 在排空窗口内停止；超时返回非 0 且锁未被主动删除。
- [ ] 强杀进程后 SCM 按恢复策略重启。
- [ ] `service uninstall --keep-data` 保留数据目录与锁；重新安装可恢复。
- [ ] 升级与回滚各一次，服务定义不变，readiness 通过。
- [ ] 事件日志可查询拒绝原因与启动失败原因。
- [ ] 非管理员执行 install / uninstall 被拒。

## 7 待定项

1. SCM 宿主实现：`golang.org/x/sys/windows/svc` 还是自实现 `StartServiceCtrlDispatcher`；前者是官方扩展库，后者零依赖但代码量大。
2. 服务账户：默认 `LocalSystem` 还是专用账户；影响 ACL 与备份目标访问。
3. `hornetctl` 是否保留为 `hornetharness service` 的别名。
4. 防火墙规则是否由安装器创建，还是由部署文档要求 operator 手工配置。

## 8 关联

* 决策：D-06、D-17。
* 条目：S-05、S-01。
* 章节：《项目规划方案》§1.2、§5.5、§11.3、§15。
* 其他文档：`docs/ops/lifecycle-and-locks.md`（待写）、`docs/ops/release-and-rollback.md`（待写）。
