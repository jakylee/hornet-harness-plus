# 阶段 3 第二增量证据（T-3-002：管理面计数器与 Windows 显式 DACL）

版本：V1.0（2026-12-01）

状态：生效。

范围：`T-3-002` 两项交付的取证——`/status` 的 `sessions` / `turns` 数据源接线，以及 Windows 上锁文件与服务数据目录的显式 DACL。

依据：《项目规划方案》§11.2、§11.3、§15 阶段 2 遗留、§19（D-17）；`docs/ops/stage2-exit-evidence.md` §四。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L1 | 首版：计数器接线与 DACL 硬化取证（阶段 2 两项遗留关闭） |

***

## 1 交付 1：管理面计数器

| 项 | 落点 | 判据 |
| --- | --- | --- |
| 只读数据源 | `internal/harness/counters` | 会话数 = `sessions.ndjson` 的完整记录数（只数换行符，半行不算）；回合数 = 账本有效条目数 |
| 装配 | `internal/harness/app/server.go` | `health.SetCounters(cnt.Sessions, cnt.Turns)`，与写链同一实例 |
| 不建目录、不加写链锁 | `counters.Sessions` | 索引缺失报 0；只读句柄独立打开；文件变化前不重复扫 |

口径说明（避免误读）：`sessions` 是**会话索引条数**（累计就绪会话），不是「当前在线连接数」；在线连接属运维层指标（规划 §11 的 `hornetharness_sessions_online`），需要连接表参与，不在只读管理面口径内。`turns` 是账本在 24h 去重窗内的有效条目数，随回合增长。

取证：

| 验收 | 证据 | 结果 |
| --- | --- | --- |
| 装配后字段不再缺省 | `go run ./tools/gate/g03_lifecycle`（首条回合之前断言字段存在且为 0） | 通过 |
| 跑过回合后非零 | 同上（真客户端两轮 echo 后 `sessions ≥ 1`、`turns` 由 0 增到 2） | 通过 |
| 读取不建目录 | `go test ./internal/harness/counters`（`TestSessionsDoesNotCreateAnything`） | 通过 |
| 半行不算记录 | 同上（`TestSessionsIgnoresTrailingPartialLine`） | 通过 |
| 缓存随文件失效 | 同上（`TestSessionsCacheInvalidatedOnAppend`） | 通过 |
| 读写并发无竞态 | 同上（`TestSessionsConcurrentAppendAndRead`，`-race` 下跑） | 通过 |
| 写方法仍 405 | `G-03`（注入计数器后重测 `POST /status`） | 通过 |

## 2 交付 2：Windows 显式 DACL

### 2.1 裁决（D-17）

不引入 `golang.org/x/sys`。需要的三个调用都是 advapi32 的老接口，标准库 `syscall` 的 `NewLazyDLL` 直连即可；为此引入新依赖会把「零外部依赖」的复制区与供应链面一起换掉，收益不抵成本。裁决与理由写在《项目规划方案》§19 D-17。

同时纠正一处事实：阶段 2 遗留里「独占句柄 + 目录 0700 + 锁文件 0600 达成同等效果」的判断**在 Windows 上不成立**——`os.Chmod` 只翻只读属性，`0700`/`0600` 落不到 ACL 上，实际生效的是父目录继承来的 ACE。因此这项不能只写判据，必须真的落 ACL。

### 2.2 实现

`internal/harness/fsacl`（Windows）+ 同签名空实现（其他平台）：

* 用 `ConvertStringSecurityDescriptorToSecurityDescriptorW` 从 SDDL 构造 `D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;<当前用户 SID>)`；
* `SetFileSecurityW` + `PROTECTED_DACL_SECURITY_INFORMATION` 写回，切断继承；
* **写后必读**：再用 `GetFileSecurityW` + `GetSecurityDescriptorDacl`/`GetAce` 读回，确认「受保护 + 三个主体都有允许 ACE」，否则报错。设置成功不等于生效。
* 装配点在 `config.Init`：目录、各子目录、锁文件逐个硬化；失败即 `init` 失败。

### 2.3 取证

| 验收 | 证据 | 结果 |
| --- | --- | --- |
| 目录受保护且三个主体齐全 | `go test ./internal/harness/fsacl`（`TestHardenDirSetsProtectedDACL`） | 通过 |
| 锁文件受保护 | 同上（`TestHardenFileSetsProtectedDACL`） | 通过 |
| 不留宽 ACE | 同上（断言 DACL 里没有 `S-1-1-0` / `S-1-5-11`） | 通过 |
| 子对象继承 | 同上（`TestHardenDirIsInheritedByChildren`） | 通过 |
| 幂等（init 可重跑） | 同上（`TestHardenIsIdempotent`：两轮后 ACE 仍为 3 条） | 通过 |
| init 的端到端事实 | `go run ./tools/gate/g03_lifecycle`（Windows 分支读回锁文件与 `data` 目录） | 通过 |

外部复核（同机实跑）：

```text
> icacls <workdir>\server.lock
NT AUTHORITY\SYSTEM:(F)
BUILTIN\Administrators:(F)
PC-20260809UNNY\Administrator:(F)

> icacls <workdir>\data
NT AUTHORITY\SYSTEM:(OI)(CI)(F)
BUILTIN\Administrators:(OI)(CI)(F)
PC-20260809UNNY\Administrator:(OI)(CI)(F)

> icacls <workdir>\data\audit.ndjson   # init 之后新建的文件
NT AUTHORITY\SYSTEM:(I)(F)
BUILTIN\Administrators:(I)(F)
PC-20260809UNNY\Administrator:(I)(F)
```

三条 ACE 都不带 `(I)`，说明继承已切断；新建文件带 `(I)`，说明目录的继承位仍然有效。

## 3 已知边界

1. **服务账户场景仍需安装器配合**：DACL 里的「当前运行账户」是执行 `init` 的身份。服务账户部署时须由该账户执行 `init`，或由安装器追加 ACL；这条已写入 `docs/ops/windows-service.md` §4.1，正式实现属阶段 5（S-05）。
2. **`sessions` 不是在线数**：见 §1 口径说明；真正的在线连接指标归运维层。
3. **非 Windows 平台不设 ACL**：`0700`/`0600` 在 Unix 上就是权限本身，空实现只为让装配点与判据保持同形。

## 4 复跑

```sh
go test ./internal/harness/counters ./internal/harness/fsacl ./internal/harness/config
go run ./tools/gate/g03_lifecycle
sh tools/ci/check.sh
```
