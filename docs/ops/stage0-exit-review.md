# 阶段 0 出口评审

版本：V1.0（2026-12-01）

状态：阶段 0 出口完成；第 7 项 D-04 重估待 owner 签字

本文件逐条对照《项目规划方案》§15 阶段 0 出口条件给出结论与证据指针，作为阶段 1 的准入凭证。结论只写「通过 / 有条件通过 / 未通过」，证据一律指向仓库内可复现的代码或日志入口，不复制结论正文。

## 1. 结论汇总

| # | 出口条件 | 结论 | 证据指针 |
| --- | --- | --- | --- |
| 1 | 握手可复现日志 | 通过 | `tools/spike/handshake/run.ps1` |
| 2 | Unix 锁删除 / 替换测试 | 通过 | `tools/spike/unixlock/`，`bin/unixlock_linux` |
| 3 | Windows 锁可行性结论 | 通过（结论可用） | `tools/spike/winlock/` |
| 4 | 设备清单原子保存且失败拒启 | 通过 | `tools/spike/inventory/` |
| 5 | 备份暂停与恢复吞吐首轮数据 | 通过 | `tools/spike/backup/` |
| 6 | 闭包规模报告 | 通过 | `docs/ops/stage0-closure-report.md` |
| 7 | owner 重估 D-04 并确认 §1.4 与 §19 | 有条件通过（待 owner 签字） | 本文 §3 |

阶段 0 判定为**出口完成**：前 6 项证据齐备且可重跑，第 7 项的技术输入已备齐，签字是 owner 动作，不阻塞实施，但签字前不得对外承诺工期。

## 2. 逐条证据

### 2.1 握手可复现日志

`tools/spike/handshake/run.ps1` 一次运行产出三段日志，落盘 `%TEMP%\hornet-handshake-<时间戳>.log`：

1. 上游 `hornet-base` 的 `internal/l1/handshake`、`internal/l2/wire` 测试，作为 `hbs/8` 对照基线，不修改上游；
2. 本项目复制闭包 `internal/basecopy/...` 的构建，证明复制后可编译；
3. `patches/F-10-hbs9` 的差异回归，覆盖 hello 携带 `app_version`、错误帧 `reason` 可选、`min_client_version` 协商三项。

实跑结果：上游通过；basecopy 构建通过；F-10 三项回归通过。

对第 2 段的口径必须写清：复制闭包**不含测试文件**，因此这一段只证明编译与结构一致，不证明行为一致。行为一致性的判定归 G-01（逐字零 diff + 已登记分叉可重放），与 `face_digest` 同一依赖链。此处不作过度声明。

### 2.2 Unix 锁删除 / 替换测试

交叉编译 `GOOS=linux GOARCH=amd64` 后在 WSL `Ubuntu-22.04` 实机执行，四项断言全过：

- 首实例取排他锁成功；
- 第二实例被拒，错误为 `resource temporarily unavailable`；
- 持锁期间文件被重命名成功——Unix 允许重命名已打开文件，锁不因路径变化而释放；
- 因此实体校验（fd 的 dev/ino 与路径的 dev/ino 比对）能识别 `2096/50672` 与 `2096/50673` 的差异。

结论写入实现约束：Unix 下实例唯一性**必须**依赖 dev/ino 实体校验，不能只依赖路径锁。

### 2.3 Windows 锁可行性结论

结论是「可用」，且给出了两条与设计假设不同的实测事实：

- 第二实例失败错误码为 `errno 32`（共享冲突），不是 Unix 风格的 `EAGAIN`；
- 持锁期间删除与重命名均被拒；卷序列号与文件索引可读；替换后文件索引变化可被识别。

### 2.4 设备清单原子保存且失败拒启

实测发现 Windows 上目录 fsync 不可用（`FlushFileBuffers` 对目录句柄返 `Access denied`），A-05 已回填为 `MoveFileEx(MOVEFILE_WRITE_THROUGH)` 方案。

失败拒启用「目录拒写」模型验证：对目标目录加 deny-write ACE 后以 `-expect-fail` 运行 spike，结果写入 `Access is denied`、清单未被创建或覆盖、`passed: true`、退出码 0。同一 spike 在可写目录下正常通过，两种权限模型都覆盖。

已知观察项（不阻塞出口，转入 G-03 实现时处理）：拒写场景下 `movefile_write_through` 一项仍报通过，因为源文件缺失被当作「不适用」。该检查在 G-03 落地时必须改为「源缺失即失败」，否则会掩盖写入链断裂。此项登记为 G-03 的 covers 补充点。

### 2.5 备份暂停与恢复吞吐首轮数据

1 GB 数据集：9.454 s、108.3 MiB/s、SHA-256 前后一致。数据只作量级参考，不构成性能承诺（D-04 重估前不对外承诺）。

### 2.6 闭包规模报告

`docs/ops/stage0-closure-report.md` 已给出方法与结果：69 包 / 146 文件 / 29,977 行，源 HEAD `cdba73dca5fbff16c9d2415a48546fb34f3073f5`，许可 Apache-2.0，import 由 `github.com/jakylee/hornet-base/internal/` 改写为 `github.com/jakylee/hornet-harness-plus/internal/basecopy/`，F-10 改动面三文件 `l2/wire/resume.go`、`l2/wire/auth.go`、`l2/wire/turn.go`。

### 2.7 门禁底座

阶段 0 的两道门禁落地状态：

- G-00 `docs`：`tools/gate/g00_docs` 已实现六项检查（引用可解析、术语禁词为零、编号唯一且已登记、表格列数一致、版本头完整、无 temp-docs 引用），`go run ./tools/gate/g00_docs` 通过，覆盖 15 个活文档；registry 状态置 `active`。
- G-01 `contract`：`tools/gate/g01_contract` 已有实现，维持 `skeleton`。

门禁判定口径的三处必要修正已内建：定义行只认表格首列编号；编号唯一性只在《项目规划方案》内判定，其他文档视为引用；`别名:路径:行号` 允许逗号分隔的多行号。

## 3. D-04 重估：待 owner 签字

重估输入按三项分列，均为阶段 0 实测数据：

| 分项 | 阶段 0 可支撑的判断 | 不确定度来源 |
| --- | --- | --- |
| 插件运行时 | 复用上游 `l3` 闭包，无新增协议面 | 插件隔离与热加载的真实失败模式未测 |
| 长期记忆（含 durable 后端） | `hbs/9` 已给持久化接口位，durable 后端为新增实现 | 后端选型未决，压测未做 |
| Web 控制台 | 不在 `hbs/9` 契约面内，可后置 | 与 Server 的鉴权复用方式未定 |

给出建议：维持 §15 的「阶段 1 = 4–6 日、阶段 2 = 6–8 日」不变，把上述三项作为阶段 3 之后的增量，不与阶段 1–2 的日历绑定。签字后本文第 7 项改判「通过」，并回填签字日期与 §1.4、§19 的确认记录。

## 4. 移交阶段 1 的三件事

1. `face_digest` 仍为 `pending_conformance`：需 A/B conformance 产物，属 G-01 的判定输入，不在阶段 0 补齐，不得以估算值填充。
2. G-01 需把「复制闭包无测试」这一事实写进判定口径：零 diff 证明同源，行为一致性靠 F-10 回归与后续 props 测试，二者不可互相替代。
3. G-03 需吸收 §2.4 的观察项：`movefile_write_through` 在源缺失时必须判失败。
