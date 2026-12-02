# 变更日志

版本号跟随阶段出口：每个阶段收口打 `vX.Y.Z` 标签，条目与 `release.json`、git tag 三者一致。
详细设计变更看《项目规划方案》的修订记录，运维动作看 `docs/ops/`。

## [0.4.10] - 2026-12-02

阶段 4 本体：备份第一增量（T-4-007）。契约仍为 `hbs/9`；G-06 仍 planned。

- 新增 `internal/harness/backup`：`Snapshot`（先 Sync 再复制、目标与目录 fsync）、`hornet-backup/1` 清单（文件集合 / sha256 / 每份 ndjson 行数与末行摘要 / `meter_entries`）、`Verify`（少、多、尺寸、摘要四类差异）、`Prune`（只清 `backup-*`，`keep<=0` 报配置错误）。
- 硬条件只有 `meters.ndjson`：缺失拒绝发布；audit / sessions / turns 存在即纳入，缺了不误伤"没跑过回合的 Server"。
- 目标两拒：落在数据目录内（会复制自身）、落在远程盘（复用 `config.IsRemotePath`）。
- CLI 新增 `hornetharness backup --to DIR [--workdir PATH] [--keep N]`：离线快照，先独占 `server.lock`，Server 在跑即退出码 4。
- 新增 `docs/ops/stage4-t4-007-evidence.md`，附离线成功与运行时拒绝两条演练记录。

## [0.4.9] - 2026-12-02

阶段 4 前置：插件账本归因进审计链（T-4-006），P1-1 收口。契约仍为 `hbs/9`。

- `pluginhost` 增 `Auditor` 端口：装载/卸载事实写审计链（`plugin/loaded`、`plugin/unloaded`），payload 与底座 `pluginledger` 同口径，写失败即撤回装载并返回 `PLUGIN_LEDGER_DEGRADED`。
- `app.openPlugins` 传入审计链与归属（`Session=server-boot`、`UserID=server`）；`g02_slice` 审计链由 11 行变 13 行，即两次装载各一条事实。
- G-12a 增两类断言：审计链归因（条数、顺序、摘要复算、整链校验）与底座账本演练交叉（`factlayers` → `groupcommit` → `factsink` → `audit` → `pluginledger` 全链装配，断言状态回到装载前、2 条审计事实、严格 LIFO）。
- 新增 `docs/ops/stage4-t4-006-evidence.md`；评估 A-7 关闭，注明账本职责按底座设计拆分（归因走审计链、演练走 pluginledger、运行形态账本保留 ndjson）。

## [0.4.8] - 2026-12-02

阶段 4 前置：插件运行时对齐底座（T-4-005，A-07）。契约仍为 `hbs/9`。

- `internal/basecopy/l1/` 就位底座四包 `pluginloader` / `pluginlifecycle` / `pluginledger` / `pluginsignature`（复制区 155 文件 / 1 296 639 字节）。
- 摘要口径统一：`pluginhost.Digest` 与 `tools/plugin-manifest` 都调 `pluginsignature.ContentDigest`；清单随之重签（`plugins.signed.json` / `plugins.sig` 字节变化，`key_id` 与公钥不变）。
- `pluginhost.LoadAll` 装载前用 `pluginloader.Load` 整体对账：清单顺序 / binding / 可用工厂不自洽即 `PLUGIN_RUNTIME_ADD_FORBIDDEN`，一个都不装。
- `pluginhost.rollback` 用 `pluginlifecycle.VerifyOrder` 核对卸载序严格 LIFO，从结构性约定变成可计算判定。
- 新增 `docs/ops/stage4-t4-005-evidence.md`；评估 A-7 的 P1-1 记为部分关闭，账本迁移单列 T-4-006。

## [0.4.7] - 2026-12-02

阶段 4 前置：记忆写入口与控制台生产装配（T-4-004）。契约仍为 `hbs/9`。

- `memrecall.Bridge` 补 `Write` / `Forget` / `Expire`，全部经 `memorygovernance` 端口（scope、保留期、审计、fail-closed 在端口里）。
- 新增 `internal/harness/memoryadmin`，挂在管理面 `/memory/write`、`/memory/forget`：只 POST、必须带 `X-Memory-Reason`、body ≤64KiB、后端错误回 500。`health.ServeExtra` 让 health 与写入口共用一个 mux，`/status` 的只读契约不变。
- `config.Server` 增 `console_listen` / `console_token`，两者皆非空才启动只读控制台；`webconsole` 的 Status 回调接真实 version / closure / 回合数 / readiness。
- 新增 `docs/ops/stage4-t4-004-evidence.md`；评估清单 A-7 的 P1-4、P1-5 关闭。

## [0.4.6] - 2026-12-02

阶段 4 前置：让 active 门禁有真实执行点（T-4-003）。契约仍为 `hbs/9`。

- 新增 `tools/slice-manifest` 与 `build/basecopy-manifest.json`（151 文件），G-01 的 `-mode=ci` 增加清单比对：新增 / 改动 / 长度不符 / 文件消失四类都报，清单缺失即失败。复制区完整性从此在 CI 有执行点，不再只有本机 `-mode=full`。
- G-03 registry notes 改为实证清单：11 条有断言的行为照列，未断言的三项（重启策略、设备清单原子保存、Windows Client 锁）显式写明并注明归属。
- G-04 收回「逐条命中终态表」：实证 1 / 4 / 6，其余写明未实证原因与归属。

## [0.4.5] - 2026-12-02

0.4.4 的 CI 修复。契约仍为 `hbs/9`。

- 远程盘判定的测试按平台分样本：Windows 用 UNC（`\\server\share\hh`），非 Windows 用 `/net/` 前缀。0.4.4 用 UNC 样本断言所有平台，Linux 上它只是个普通相对路径，`unit-tests` 因此红——这不是实现的问题，是测试假设跨了平台。
- 0.4.4 的 `commit-lint` 红是标题 78 字超过 72；本条标题按 72 字约束写。

## [0.4.4] - 2026-12-02

阶段 4 前置的纪律项（T-4-002）。契约仍为 `hbs/9`。

- `config.Save` 补文件与目录 fsync（写 → fsync → close → rename → 目录 fsync），崩溃后不再可能拿到空配置。
- `ResolveWorkdir` 拒绝远程盘数据根：UNC 直接拒，盘符路径用 `GetDriveTypeW` 判 `DRIVE_REMOTE`（标准库 syscall，不引 `x/sys`）；非 Windows 只认显式网络挂载前缀，避免容器 overlay 被误判。
- `clientrt.newRunID` 熵源失败即报错，不再回退时间戳；熵源抽成 `runRand` 以便注入测试。
- `pluginhost.rollback` 改为按装载顺序逆序卸载（严格 LIFO），不再按 id 字典序。
- 新增 `docs/ops/stage4-t4-002-evidence.md`；评估行动清单 A-6 关闭、A-7 的 P1-2 关闭。

## [0.4.3] - 2026-12-02

阶段 4 前置的 P0 修复（T-4-001）。契约仍为 `hbs/9`。

- `reservation`：新增 `ErrStorage`（写盘失败）与 `ErrConflict` 分开；`Reserve` 复用校验 `request_id` / 额度；新增 `MaxCallIndex()` 与 `Reconcile()`（有计量证据结算、无证据转 `unknown`，都不重发调用）。
- `modelgw`：结算写盘失败即置毒、本进程不再发调用；`call_index` 从账本恢复；取消按 D-18「已派发照计」结算（`Stats.Canceled`）；导出 `MeterDigest` 统一摘要口径；`MeterSink.Path()`。
- `wiring`：`SpillProvider` 转发 `ProvideTurnCtx`，回填 `Provider` 保持内层标识，不再绕过治理接口。
- `app`：计量 sink 打开后、准入装配前执行启动对账，失败拒启。
- 决策：D-18（取消照计）、D-19（`RequestID` 不进 `Bind`，不升 `hbs/10`）。
- 新增 `docs/ops/stage4-t4-001-evidence.md`；评估行动清单 A-1～A-4、B-0 转为已关闭。

## [0.4.2] - 2026-12-01

阶段 3 出口签署后的收口修订。契约仍为 `hbs/9`。

- 修复 `modelgw` 传输错误分类：拨号超时/拒绝先判 `net.OpError` 的 `dial`，归 `NotDelivered`；用户取消仍优先，非拨号 deadline 仍为 `unknown`。避免“请求未送达”被记为不确定而无法退款或有界重试；补 3 条分类测试。
- 阶段 3 出口评审由 owner 签署（V1.1 accepted），README、MEMORY、open-questions、release.json 与 gate-registry 统一为 9/15 active。
- CI 增加 `g12-extension` 作业，G-12 不再只依赖本地 `check.sh`。

## [0.4.1] - 2026-12-01

阶段 3 交付补齐：工具与上下文接线（T-3-011）。契约仍为 `hbs/9`。

- 新增 `internal/harness/wiring`：从闭包读一次允许面（`settings.tools.allow`）、拒绝面（`settings.tools.deny`）、审批挂载点（`capabilities.actuate.approval_mount`）、上下文外置阈值（`settings.context.spill_max_bytes`），装配层据此拒启或放行。
- 装配改动：`VisibleCaps` 不再硬编码 `echo`，改由 `VisibleCaps(运行时 ∩ 允许面)` 给出（真值为 `echo.route`）；`ToolsAllow` 用同一份 `Allow`；删掉 `app/server.go` 里重复读闭包的 `toolsAllow()`。
- `context.spill` 有了消费者：`wiring.SpillProvider` 在阈值 >0 时把超长回合输入外置、只回填 ref/摘要/预览；阈值默认 0，生产路径不变。
- 门禁新增 `checkWiring`（读真闭包、可见面两向卡、三类拒启、真外置真落盘）。`tools.deny` 非空仍只做拒启——拒绝面未实现，不静默忽略。

## [0.4.0] - 2026-12-01

阶段 3（拓展层）出口。契约仍为 `hbs/9`。

- 新增 `internal/harness/webconsole`：只读控制台——仅回环绑定、Bearer/query 令牌（常量时间比较）、跨源 `Origin` 403、写方法一律 405（没有第二个写入口）。门禁 `checkWebConsole` 用 httptest 直打 handler；G-12b 转 `active`，父判据 G-12 随之 `active`。
- 门禁总账：13 门 / 15 判据，`active` 9、`planned` 6（G-06～G-11 属阶段 4–5）。
- 新增 `docs/ops/stage3-exit-review.md`：出口条件逐条判定通过；**并明确列出未完成项**——工具派发接线（capability / approval / ports）未做、Web 控制台未默认启动、插件仅两个、记忆写入入口属阶段 4。
- 版本跨到 0.4.0（阶段出口版本），tag `v0.4.0`。

## [0.3.11] - 2026-12-01

阶段 3 第八增量（`T-3-009`）：100 回合对账与粗压测报告（只进报告，不进门禁）。

- 新增 `tools/report/stage3`：真进程 + 真 bundle 跑 N 条回合后核对回合账本行数与 id 去重、计量行、会话索引、插件账本行与链、溢写目录，并给出端到端延迟分布。
- 产出 `docs/ops/stage3-100turn-report.md`：100 行账本无重复、计量 0 行（echo 不计量）、插件账本 2 行链完整、p50 106ms / p95 111ms、吞吐 9.4 回合/秒。
- 口径纠偏两处：会话索引行数应等于回合数（每条 CLI 调用是一条新连接）；最慢回合不能拿「最后一条」充当。

## [0.3.10] - 2026-12-01

阶段 3 第七增量（`T-3-008`）：上下文截断与溢写。契约仍为 `hbs/9`。

- 新增 `context.spill` 插件：≤4096 字节内联、超阈值溢写到 `<data>/spill/`（0600 + fsync）、返回摘要/字节数/512 字节预览；`Get` 校验摘要，改过即拒。
- 配额 64 MiB fail-closed（`SPILL_FULL`，不删旧证据）；`Load` 统计已有占用，配额不因重启清零。
- 清单增 `context.spill@0.1.0 order=20` 并重新签名；`app.openPlugins` 注册第二工厂。
- G-03 6d 升级：账本 ≥2 行 `load`，且 memory.durable(order 10) 必须先于 context.spill(order 20)。
- 单测 4 例。
- **边界**：尚无消费者——工具派发与审批链未接线。

## [0.3.9] - 2026-12-01

阶段 3 第六增量（`T-3-007`）：插件签名工具链与 Server 装配。契约仍为 `hbs/9`。

- 新增 `tools/plugin-manifest`：密钥生成 / 清单签名 / 产物自检；摘要由工具计算（源清单自填会被覆盖，改版本号绕不过版本绑定）。产物 `build/plugins.signed.json`、`plugins.sig`、`plugins.pub` 入库，私钥不入库。
- 新增 `internal/harness/pluginbuiltin`：`memory.durable` 插件（Load 打开记忆库与治理端口，Unload 关句柄）。
- `app.openPlugins`：读三件套 → 校验签名 → 注册工厂 → 按清单固定顺序 `LoadAll`；缺任一产物拒绝启动。
- `RunServer` 的 `AuthOptions.Cognition` 改由插件提供；关闭时逆序卸载并关闭账本。
- `pluginhost` 增加 `Instance(id)`。
- G-03 增 6d：启动后插件账本至少一行 `load` 且含 `memory.durable`，链完整。
- **边界**：目前只有一个插件；生产密钥轮换未做。

## [0.3.8] - 2026-12-01

阶段 3 收口：召回端到端判据。契约仍为 `hbs/9`。

- `tools/gate/g12_extension` 增 `checkRecallEndToEnd`：`memorystore` + 治理端口 + `hubsvc` 真实审计链（`standard` 档），写入摘要与召回摘要必须相等，审计链必须出现 `memory/recall` 且载荷摘要非空、链未降级。
- `tools/gate/g03_lifecycle` 增 6c：未声明召回的场景跑完两条真回合后，记忆库文件不得存在、审计不得有 `memory/recall`——证明「装配之后仍然是关的」，而不只是单测里 `Injecting()==false`。
- 口径纠偏：审计链只存载荷摘要，因此判据从"链里能找到命中摘要"改为"召回摘要相等 + 事件存在且载荷摘要非空"。

## [0.3.7] - 2026-12-01

阶段 3 收口补丁（`T-3-005` R2 + 插件作业 gofmt 修正）：记忆真正接进回合。契约仍为 `hbs/9`。

- `internal/harness/app/memory.go`：审计链适配器（`Record` → `AuditLog.Append(rec, nil)`）、`openMemory` 装配 `<data>/memory/entries.ndjson` 与治理端口、`memoryDeclared` 读闭包 `settings_flat["settings.memory.default_recall"]`。
- `RunServer` 的 `AuthOptions.Cognition` 不再为 nil：场景声明召回时经治理端口召回，未声明时端口不注入也不落事件。
- `memoryDeclared` 的默认值是**关**：缺闭包、坏 JSON、类型不对都按未声明处理。
- 修正上一条提交（`ebf302e`）的 `gofmt` 红：`internal/harness/pluginhost` 未格式化，CI 的 `gofmt (non-copy)` 作业因此失败。
- 单测 `memory_test.go` 六种声明形态。
- **仍未做**：端到端召回演练（G-03 增段）、记忆写入入口、反思（阶段 4）。

## [0.3.6] - 2026-12-01

阶段 3 第五增量（`T-3-006`）：插件运行时，参照 dsh 的扩展立场。契约仍为 `hbs/9`。

- 新增 `internal/harness/pluginhost`：构建期清单 + `key_id`/ed25519 签名校验 + `(order, id)` 固定装载顺序 + `Seal` 后禁注册 + 清单外 id 拒装 + 失败逆序回滚 + `pluginledger.ndjson` 逐行串链（fsync、篡改断链可检出）。
- 明确不照抄 dsh 的一处：dsh 用 `node:vm` + `vmTimeoutMs` 跑宿主半边；Go 侧没有等价可撤销沙箱，因此本包**不执行外来代码**，插件只能是编译期工厂——差异写进证据文档而不是含糊过去。
- `tools/gate/g12_extension` 增 G-12a 判据 `checkPlugins`；G-12a 转 `active`（summary 8/7）。
- 单测 3 例：顺序与账本、装载失败回滚、篡改断链。
- **未完成**：Server 未装配 pluginhost；构建期签名工具链与密钥轮换未做；G-12b Web 仍 planned。
- 文档：`docs/ops/stage3-t3-006-evidence.md`。

## [0.3.5] - 2026-12-01

阶段 3 第四增量（`T-3-005`）：记忆召回接线面。契约仍为 `hbs/9`。

- 新增 `internal/harness/memrecall`：实现 `ports.Cognition` 的召回一半，经 `memorygovernance` 治理端口取命中摘要；`DefaultRecall=false` 时不召回也不落事件，跨用户为空，审计不可写时错误与空命中同时成立。
- 反思一半（`Settle`）明确返回 `ErrReflectNotConnected`，绝不返回「零断言已对账」；回合循环按既有口径记 `session/degraded` 后继续。
- 不改 `turn.go` / `hubsvc`：底座已有唯一召回点 `recallMemory`，本增量只补实现侧，不动 G-01 的逐文件重放判据。
- **未完成**：服务端 `AuthOptions.Cognition` 仍为 nil（缺审计链适配器与场景声明读取），生产回合暂不召回。
- 文档：`docs/ops/stage3-t3-005-evidence.md`。

## [0.3.4] - 2026-12-01

阶段 3 第三增量（`T-3-004`）：长期记忆落地到 durable 后端，子判据 G-12c 转 `active`。契约仍为 `hbs/9`。

- 新增 `internal/harness/memorystore`：`<data>/memory/entries.ndjson` 追加日志，`put` / `del` 各一行、先 fsync 后改内存，重放开库恢复；删除用 tombstone（重放不复活）；坏行拒绝启动。
- 该包只实现 `memorygovernance.Backend`（同时满足 `forgetcascade.Copy`）的 7 个方法；召回算法、跨用户判定、事件落盘全部留在 `memory*` 治理端口，**不出现第二召回协议**。
- 新增门禁 `tools/gate/g12_extension`：断言 scope 与级联删除（缺 `reason` 的 forget 零删除）、`memory/write|recall|forget` 三类事件、审计降级时召回 fail-closed、关库重开后 durable 仍在、TTL 过期清理，并扫描 `internal/harness` 禁止第二召回入口。G-12a / G-12b 未实施，门禁显式 SKIP。
- `build/gate-registry.json`：G-12c 转 `active` 并记 `notes`；summary `active` 7 / `planned` 8（总判据数仍 15）。
- `tools/ci/check.sh` 增加 G-12c 一步。
- 文档：`docs/ops/stage3-t3-004-evidence.md`。

## [0.3.3] - 2026-12-01

阶段 3 第二增量（`T-3-002`）：阶段 2 两项遗留关闭。契约仍为 `hbs/9`。

- 管理面计数器接线：新增 `internal/harness/counters`，`/status` 的 `sessions` 取会话索引的完整记录数、`turns` 取账本有效条目数，装配时由 `app.RunServer` 注入；读数不建目录、不碰写链的锁，按文件变化缓存。
- Windows 显式 DACL（D-17）：新增 `internal/harness/fsacl`，`init` 用标准库 `syscall` 调 advapi32 给工作目录、各子目录与锁文件设**受保护 DACL**（当前用户 / SYSTEM / Administrators 完全控制、切断继承），写后读回校验；不引入 `golang.org/x/sys`。
- 纠正阶段 2 遗留中的一处判断：`0700`/`0600` 在 Windows 落不到 ACL（`os.Chmod` 只翻只读属性），原「mode 等价判据」不成立。
- `G-03` 增加两类断言：`/status` 计数器随回合增长（真客户端两轮 echo），以及 `init` 之后锁文件与 `data` 目录的 DACL 事实（Windows 分支读回 ACE 集）。
- 文档：`docs/ops/stage3-t3-002-evidence.md`；`docs/ops/windows-service.md` 补 §4.1 ACL 小节。

## [0.3.2] - 2026-12-01

阶段 3 第一增量（`T-3-001`）：模型治理、准入与回合编排。契约仍为 `hbs/9`，帧与握手语义不变。

- 新增 `internal/harness/modelgw`：提供方抽象、OpenAI 兼容真实提供方（错误按「未送达 / 明确失败 / 不确定」分类）、脚本化故障注入、唯一调用入口（核验租约 → 审批 → 预占 → 调用 → 计量 → 结算 / 退款 / `unknown`，回退逐跳重新审批）。
- 新增 `internal/harness/admission`、`approvalref`、`reservation`、`selfcheck`：令牌桶 / 租户配额 / 会话上限 / 回合级槽位租约；Ed25519 回执签发与参数、额度绑定；`reserved → settled / refunded / unknown` 预占账本（append + fsync）；IC-02～IC-04 与 RC-01 / RC-03 只读对账。
- F-02：准入插在 owner 解析之后、`recallMemory` 之前，拒绝落 `session/degraded` + `TypeError` + `reason=admission` 并保住连接；槽位租赁绑定回合上下文；回合计量改为可跳过治理层已写行。patch 只含 `turn.go` 三处，接口与装配开关放新增文件。
- 计量写入点前移到结算处，`settled` 必能在 `cost/meter` 找到同 `turn_id`、同摘要的行；`unknown` 不自动重试、不自动退款。
- 门禁 `G-04`（turn）、`G-05`（model）置 `active` 并入 CI 与 `tools/ci/check.sh`。
- 证据：`docs/ops/stage3-evidence.md`。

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
