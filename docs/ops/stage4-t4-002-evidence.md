# 阶段 4 前置 · T-4-002 证据：纪律项与插件回滚序

版本：V1.0（2026-12-02）

状态：生效。

范围：评估行动清单 A-6（P1-9 配置 fsync、P1-10 `run_id` fail closed、P1-11 远程盘拒启）与 P1-2（插件回滚严格 LIFO）。

依据：`code-design-assessment-2026-12-01.md` §4；《docs/standards/engineering.md》§3.6、§3.12。

责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-02 | L1 | 首版：三项纪律修复与 LIFO，附测试 |

***

## 1 P1-9 配置落盘补 fsync

`config.Save` 原来是 `os.WriteFile(tmp)` → `os.Rename`，少了文件 `Sync`：崩溃后可能拿到「长度对、内容空」的配置，而配置是启动的第一道门。现改为**写 → 文件 fsync → close → rename → 目录 fsync**（目录 fsync 在 Windows 降级，Unix 真做，与 `devicecheck` 同口径）。

测试：`TestSaveIsDurableAndClean`（内容以换行结尾、`.tmp` 不残留）。

## 2 P1-10 `run_id` fail closed

`newRunID` 原来在 `rand.Read` 失败时退回时间戳字符串。时间戳可预测，两个客户端撞上同一纳秒就会共用 run_id，outbox 的「一次运行一条链」退化成两条链共用编号。现改为**熵源失败即返回错误**，由 `loadRun` 上抛、`Open` 失败。熵源抽成包级 `runRand`，让 fail closed 可被测试注入。

测试：`TestRunIDFailsClosedWithoutEntropy`（注入失败即报错；正常路径形如 `r-` + 12 hex）。

## 3 P1-11 远程盘拒启

`ResolveWorkdir` 在 `filepath.Abs` 之后判远程路径，命中即 `ErrRemotePath` 拒启。判定按**盘类型**而不是字符串前缀：映射盘（`Z:\…`）看着与本地盘一样，只有问系统才知道它在网上；UNC 连盘符都没有。

- Windows（`remote_windows.go`）：UNC 前缀直接拒；盘符路径用 kernel32 `GetDriveTypeW`，`DRIVE_REMOTE` 即拒（标准库 syscall 直连，不引 `x/sys`，遵守 D-17）。
- 非 Windows（`remote_other.go`）：只认 `/net/`、`/smb/`、`/cifs/`、`/nfs/` 显式挂载前缀。不用 `statfs` 判类型——容器与 CI 的 overlay/tmpfs 会被一律判成「非本地」，把测试环境全打红。

测试：`TestResolveWorkdirRejectsRemote`（UNC 拒、网络前缀拒、本地目录通过）。

## 4 P1-2 插件回滚严格 LIFO

`rollback` 原来把已装载 id 按**字典序**逆序卸；装载是按 `(order,id)`，两者只是碰巧对当前两个插件一致。现改为按 `h.order` 逆序遍历，只卸真正装载过的 id。

测试：`TestRollbackIsReverseLoadOrder`（order=10 的 `z` 先装、order=20 的 `a` 后装，回滚顺序必须是 `a,z`——字典序会给出 `z,a`）。

## 5 边界

- 目录 fsync 在 Windows 上仍降级：目录句柄不可 Flush，这是平台限制，不是遗漏（`devicecheck` 同样处理）。
- A-5（P1-6～P1-8：让 active 门禁有真实执行点）与 A-7 其余项（P1-1 插件对齐底座、P1-4 记忆写入、P1-5 Web 生产装配）仍待办。
