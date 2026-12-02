# 代码设计评估意见

版本：V1.1（2026-12-02）

状态：issued（V1.1 修订：明确基线、公开评分权重、下放 P0-2、修正 P1-3、补 spill 归因后果与行动清单；A-1～A-7 已于 2026-12-02 关闭并附证据；基线修复 `26a7918`）。

范围：以仓库现有 Go 代码为准，核查分层、核心链路、拓展层与门禁实现的设计正确性；覆盖 `internal/basecopy`、`internal/harness`、`cmd`、`tools`、`patches`。不重新裁定 D-01～D-17。

依据：《项目规划方案》V0.18 §4.5、§5、§6、§7、§14；《docs/standards/engineering.md》V3.0 §3、§5；A-01～A-07；`build/gate-registry.json`；现有代码逐行核查结果。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L3 | 首版：基于代码的设计正确性评估，结论、问题清单与修改顺序 |
| R2 | 2026-12-02 | L3 | V1.1：固化评估基线；公开评分权重；原 P0-2 下放为 P1-0；原 P1-3 下放为 P2；补充 spill 的提供方身份/计量后果；新增 §9 行动清单 |

***

## 1 结论

**7.2/10。架构骨架正确，正常路径的主要机制是真实存在的；但异常/崩溃/取消链路与拓展层接线没有闭合，不能判定整体设计正确。**

本评估的基线是 **2026-12-02 工作区**（HEAD `fc3ac24` + 未提交改动），不是 `v0.4.2` tag；`modelgw` 的自定义 Transport、`httptrace` 与 `A-02 V1.1` 目前都只在工作区。详见 §7。

V1.1 定级调整：原 P0-2 下放为 P1-0（契约缺口，当前调用路径不可外部利用）；原 P1-3 下放为 P2（清单外工厂不可被 `loadOne` 装载）。P0 主体保留 P0-1、P0-3、P0-4。

| 维度 | 分 | 权重 | 依据 |
| --- | --- | --- | --- |
| 分层与依赖 | 9.0 | 20% | 107 个包无循环；`basecopy` 零依赖 `harness`；Client 运行期不碰治理与模型 |
| 核心链路正常路径 | 8.0 | 30% | 唯一准入点、审批验签、reservation 终态、先计量后结算真实成立 |
| 异常与崩溃路径 | 5.0 | 15% | 结算写盘失败与崩溃恢复会重复调用/重复计量；取消仍可能计费 |
| 拓展层 | 6.0 | 15% | 插件/记忆/Web 有真实机制，但分别是第二套协议、半接线、未接生产 |
| 门禁证据 | 6.5 | 10% | active 自述强于实际断言；G-01 两条判据 SKIP，G-03 三项 cover 无断言 |
| 工程纪律落地 | 7.0 | 10% | 配置落盘缺 fsync、`run_id` 有非随机回退、网络盘拒启缺失 |
| **加权** | **7.2** | **100%** | 按 20/30/15/15/10/10 加权；扣分集中在「能跑通但不闭合」的路径 |

## 2 设计合理且应保留的部分

* **依赖方向干净**：`go list -deps` 确认 `internal/basecopy/...` 不以任何形式依赖 `internal/harness/...`，`harness` 不依赖 `patches`，全图无环；`patches/` 四个包只被 `go test ./patches/...` 触发，不进生产依赖图。
* **形态隔离在运行期是真的**：`app/server.go:48-90` 先建写链、身份与治理，再 `hubsvc.Start`；两个 Client 入口只走 `admin.LoadBundle` + `nodeclient/clientrt`，不初始化模型、审计写盘或备份；缺 `cfg.Server` / `cfg.Client` / bundle 路径均拒启。
* **准入点唯一且 fail-closed**：钩子定义 `basecopy/l2/hubsvc/admit_hook.go:90-106`，唯一调用 `turn.go:743`，唯一生产装配 `app/governance.go:196-221`；`admission.go:161-241` 先预算、后令牌桶/配额、槽位最后取，拒绝发生在 `MarkPending` 与 `RunTurn` 之前。
* **审批与预占在正常路径闭合**：`approvalref.go:292-355` Ed25519 验签与参数绑定，`reservation.go:182-247` 终态转换先写盘、终结态幂等，回退重新审批、重新预占、新 `call_index`（`governed.go:146-207`）。
* **耐久队列主体真实**：`clientrt/outbox.go:79-161,179-210` 的正文→条目→`run.json` 顺序、Ack 先删条目再删正文、RunID 代际与 `StaleFrames` 隔离都在代码里；不是只有文档。
* **长期记忆的治理协议正确**：`memorygovernance.go:197-245` 召回先落 `memory/recall` 事件再返回，审计不可写时 fail-closed；`memorystore.go` 追加日志 + tombstone、坏行拒启，G-12c 有端到端证据。

## 3 P0：阶段 4 前必须处理或裁决

### P0-1 结算写盘失败与崩溃恢复会把同一笔调用重新送出去

`modelgw/governed.go:228-239`：计量 `Meter.Record` 成功后，若 `Ledger.Settle` 返回错误，函数直接返回；**既没有 `MarkUnknown`，也没有 `Approvals.Release`**，账本停在 `reserved`。同一意图重发时，`reservation.go:162-168` 对 `Reserved` 原样返回旧记录，`governed.go:178-185` 会再次真实调用提供方，`settleCall` 再写一行 `cost/meter`。

同类问题更严重：`governed.go:250-256` 的 `call_index` 计数器是进程内 map，重启后回到 0；`reservation.Open` 只折叠最后状态，不把「已调用未结算」转为 `unknown`。规划 §6.5-5 与 A-02 §2.6 要求「已调用、结算前崩溃 → 对账，无法证明转 unknown，禁止自动重试」，现有代码没有这条恢复路径。

**判定：违反，且是资金相关缺口。** 这不是文档措辞问题，必须改代码：结算失败分支转 `unknown`；启动扫描 `reserved` 且已有计量行的记录；`call_index` 从账本恢复而非内存从零开始。

V1.1 补充修法边界：`Ledger.Settle` 失败既可能是 I/O/append 失败，也可能是状态冲突（已 settled/refunded/unknown）。只有 I/O 失败才应尝试 `MarkUnknown`；状态冲突应保留原状态，不能伪装成 unknown。若 `MarkUnknown` 本身也失败，必须 fail closed，交由启动扫描与对账处理。启动扫描应按 `(turn_id, provider, call_index)` 匹配 `cost/meter`，只把“已有计量行”的 `reserved` 转 `unknown`；`call_index` 从账本键推导最大值。P2「`Reserve` 对 `Reserved` 复用不校验内容」应并入本项修复，否则旧记录仍可能被错误续跑。

> 原 P0-2 已下放为 P1-0（契约缺口，当前调用路径不可外部利用），见 §4。理由是 `Authorize` 与 `Bind` 都在 Server 内自签自验，客户端不能注入回执；未绑定 `Quota/UserID` 仍是契约缺陷，但不足以单独支撑 P0 资金风险。

### P0-3 `context.spill` 包装器破坏治理调用接口

`wiring/spill.go:8-13,66-71` 的 `Provider` 接口只有 `ID()` 和 `Provide(string)`；`WrapProvider` 启用阈值后返回 `*SpillProvider`，不转发 `ProvideTurnCtx`。`governed.go:105-111` 的旧接口 `Provide` 恒拒；`basecopy/l1/turn/turn.go:167-181` 优先断言 `CtxContextual`，失败后回落旧接口。结论：**只要 `settings.context.spill_max_bytes > 0`，所有真实模型回合都会失败**。当前样本闭包没有该键（`dist/.../closure.json:145-199`），G-12 用 echo provider 验证，所以未被发现。阶段 4 若要启用外置上下文，这是阻塞项。

V1.1 补充：即使补上 `ProvideTurnCtx` 转发，`SpillProvider.ID()` 仍返回 `inner.ID()+"+spill"`；Server 的 `gov.Metered(rec.Provider)` 只认 `llm.<model>`，启用 spill 后可能被判定为“未由治理层计量”，从而重复写一行 `cost/meter`。修复必须同时保持提供方身份不变（或让 `Metered` 识别装饰器），并增加 `spill_max_bytes>0` + 治理提供方的端到端用例，不能只测 echo。

### P0-4 取消语义与计费顺序冲突，需要 owner 裁决

`hubsvc/turn.go:768` 先执行 `RunTurn`，其中治理层已经写完 `cost/meter` 并 `settled`；`:812-814` 才做派发前取消检查，`:1194-1209` 的 `settleCanceledUndispatched` 只落 `turn/result` 与去重索引，不退款、不回滚计量。代码注释 `:809-811` 已自认危害包括「多花一次模型钱」。规划 §6.3 第 7/8 行与 A-02 §2.6 要求「派发前取消不写 `cost/meter`」。这不是偶发 bug，而是调用顺序与口径冲突；我不代为改口径，建议 owner 裁决「修顺序」还是「调整条款」。

V1.1 补充：取消发生在 `RunTurn` 之前时，`turn.go:160-163` 已检查 `ctx.Err()`，不会调用模型；实际冲突窗口是“模型调用已经发生、但派发前取消”。因此本项应定性为 **P0 裁决项**，而不是无条件的设计错误。若 owner 选择“派发前取消不写 cost/meter”，需要把计费时点后移到派发确认，属于契约口径调整，不只是改一行顺序。

## 4 P1：设计未闭合

| # | 问题 | 代码证据 | 影响 |
| --- | --- | --- | --- |
| P1-0（原 P0-2） | 审批回执未绑定额度与用户 | `approvalref.Bind`（`approvalref.go:335-355`）比较动作、RequestID、provider、model、参数摘要、callIndex、intent/turn，未比较 `Quota` 与 `UserID`；`RequestID`（`:78-87`）也不含这两项 | 契约缺口；当前调用路径由 Server 自签自验，外部不可直接利用；修复可先在 `Bind` 比较字段，改公式走 F-10 |
| P1-1 | 插件运行时是第二套协议 | A-07 `docs/adr/A-07-extension-layer.md:30-35` 要求只经底座 `pluginloader/pluginlifecycle/pluginledger/pluginsignature`；`pluginhost.go:37-48,122-207,335-442` 自建 manifest、签名码与账本，未 import 底座四包 | 违反 A-07；底座向量与运行时插件清单互不校验 |
| P1-2 | 插件回滚不是严格 LIFO | `pluginhost.go:257-271` 按 id 字典序逆序卸载，而装载按 `(order,id)`；当前两插件会按 `memory.durable → context.spill` 卸，正确应为逆序 | 卸载顺序错，依赖插件可能先被卸载 |
| P1-4 | 长期记忆只有召回半边接生产（阶段 4 计划内） | `app/server.go:168` 只注入 `Cognition: plugins.Memory.Bridge()`；`memrecall.go` 只实现 `Recall`，`Settle` 恒返回 `ErrReflectNotConnected`；生产无 `Write/Forget/Expire` 调用点 | 生产库只被读、不被写；每回合反思必降级 |
| P1-5 | Web 控制台未接生产装配（阶段 4 计划内） | `webconsole` 只被自身单测与 G-12 门禁引用，`app/server.go:184-215` 起的是 health 管理面；G-12 的 Status 是假数据 | G-12b 证明的是 handler 语义，不是生产能力 |
| P1-6 | G-01 active 但两条核心判据在 CI 与本地预检都 SKIP | `g01_contract/main.go:118-126`；`.github/workflows/gates.yml` 与 `tools/ci/check.sh:79` 均用 `-mode=ci`；workflow 注释声称 G-03 前置会跑 full，但 G-03 未调用 G-01 | 复制区完整性与 patch 重放没有自动执行点 |
| P1-7 | G-03 声明覆盖但无断言 | `build/gate-registry.json` cover「重启策略、设备清单原子保存、Windows Client 锁」；`g03_lifecycle/main.go` 无对应断言 | active 自述强于执行证据；抽查支持，仍需逐项核对 |
| P1-8 | G-04 未逐条命中终态表 | `g04_turn/main.go:325` 自述只命中 1/4/6；registry notes 承认 2/3/5/7/8/9 本轮不判 | 规划 §14.2「逐条命中」未达成 |
| P1-9 | 配置落盘缺 fsync | `config/config.go:265-275`：`os.WriteFile(tmp)` → `os.Rename`，无文件 `Sync` 与目录 fsync；对比 `devicecheck.go:104-134` 是合规实现 | 崩溃后配置可能为空或半新；违反 §3.6 |
| P1-10 | `run_id` 有非加密随机回退 | `clientrt/outbox.go:343-348`：`rand.Read` 失败即退化为时间戳字符串 | 违反 §3.12 安全随机源；应 fail closed |
| P1-11 | 网络盘 / UNC / 映射盘未拒启 | `config/config.go:114-129` 只做 `filepath.Abs`；全仓无远端路径检测；A-04 自述 spike 未覆盖该项 | 违反 §3.6 与 §5.5 |

> 原 P1-3 下放为 P2：`loadOne`（`pluginhost.go:230-245`）在取工厂前先查清单，清单外 id 直接 `CodeNotDeclared`，动态装载并未被绕过；剩余问题是 `Register` 在 `Seal` 前接受未声明 id，属一致性/清洁度缺口。

## 5 P2：应在阶段 4 前置对账中处理

* **meter 是两个写句柄而非结构性单写**：`hubsvc/meter.go` 与 `modelgw/metersink.go` 各自持有 `<data>/meters.ndjson`，digest 口径分别是 `ReplyDigest` 与 `digestText(turnID,provider,callIndex)`；当前靠 `governance.go:190` 的全局钩子互斥，不是结构性约束。
* **预算状态只在进程内**：`approvalref.go:113-116` 的 `spent/reserved/issued` 重启归零，与审计报告列出的「预算前置视图仅进程内」一致，需在阶段 4 明确是否持久化。
* **wiring 有读入但不生效的字段**：`NodeDeclare`、`FallbackChain` 无消费者，`SpillRequired()` 无调用点，`MinSpillBytes=4096` 与 `ctxspill.go` 的 `inlineLimit=4096` 是两处独立常量。
* **reservation 复用不校验内容**：`reservation.go:162-168` 对 `Reserved` 直接返回旧记录，不比对新的 `RequestID` / `ApprovalRef` / `Quota`。
* **插件注册面接受清单外工厂**（原 P1-3）：`pluginhost.go:188-200` 在 `Seal` 前允许 `Register` 任意 id；`loadOne:236-245` 已拒绝清单外 id，因此不会变成运行期加载。建议在 `Register` 时同时校验清单，避免死登记。
* **自修补与周期对账仍是阶段 4 工作**：`selfcheck` 只读，无 `reconcile/diff` 事件与定时器；这部分属规划内遗留，不计为隐瞒缺口。
* **门禁资产与检查对象错配**：`build/term-banned.json` 声明的禁词是 `harnessd`、`Backup Holder` 等，G-00 硬编码 `\b(Hub|Node)\b`，不读该资产；`g12_extension/main.go:1-4` 的文件头仍写 a/b 为 planned，与代码实际执行相反。
* **补丁目录 ADR 缺失**：F-02、F-04、F-07 目录无本地 `adr.md`，G-01 不校验；F-07 只外指 A-05。

## 6 修改顺序建议

| 顺序 | 内容 | 预估 | 说明 |
| --- | --- | --- | --- |
| 0 | 固化基线：提交/暂存未提交的 `modelgw` Transport、A-02 V1.1、config 注释与评估文档；记录 base commit | 0.5 日 | 不先固化，行号与结论无法按 tag 复现 |
| 1 | P0-1 + P0-3：结算失败分流、启动扫描 reserved、`call_index` 落账、`Reserve` 复用校验；`WrapProvider` 转发 `CtxContextual` 并保持提供方 ID | 1.5–2 日 | 不改契约口径，纯修复；补 spill>0 的治理回合测试 |
| 2 | P1-0（原 P0-2）：额度与用户进 `Bind`；是否改 `RequestID` 走 F-10 裁决 | 0.5–1 日 | 涉及冻结基线与威胁模型，不能静默改 |
| 3 | P0-4：owner 裁决取消/计费口径，再改 `turn.go` 计费时点 | 裁决 0.5 日 + 实现 1 日 | 我不代为拍板 |
| 4 | P1-6～P1-8：让 active 门禁有真实执行点；G-01 full 至少在开发机前置跑一次 | 1 日 | 解决「声明即通过」 |
| 5 | P1-9～P1-11：配置 fsync、`run_id` fail closed、网络盘拒启 | 0.5–1 日 | 纪律项，机械修 |
| 6 | P1-1～P1-5：插件对齐底座、记忆写入/反思入口、Web 生产装配 | 阶段 4 排期 | 属拓展层未闭合，需进任务卡 |

第 1、4、5 项建议并行；第 2 项需先裁决是否走 `hbs/10`，不要绕过 F-10。

## 7 核查边界与说明

* **基线**：本评估基于基线修复提交 `26a7918`（`modelgw` 独立 Transport/`httptrace` + A-02 V1.1），其父提交是 `fc3ac24`（v0.4.2）。`v0.4.2` tag 本身不含该修复；按 tag 复核会看到旧的 `modelgw` 实现，行号也会漂移。
* 基线修复与评估文档拆成两个提交：`26a7918` 是代码 + ADR；本文件随评估文档提交入库。干净 clone 应按 `26a7918` 及其后一个提交复现本报告。
* 本轮核查以只读为主，未修改生产代码；工作区中的 `26a7918` 由基线修复提交固化，评估文档、任务卡与状态指针在第二个提交中固化。
* 多次出现的「阶段 4 未开工」项（备份、恢复、自修补、周期对账）是规划内遗留，本报告将其与「声称已通过但未闭合」的问题分开计。
* 评分是判断，不是门禁输出；权重已在 §1 公开，每条结论均给出可定位的代码证据，可由 owner 逐条复核后推翻。

***

## 8 与其他报告的关系

* `project-assessment-2026-12-01.md`：全项目治理与进度视角，8.3/10；本报告下钻到代码闭合度，7.2/10。
* `implementation-assessment-2026-12-01.md`：阶段 0–2 实施评判；`discipline-review-2026-12-01.md`：过程纪律；两报告结论继续有效。
* `stage3-exit-review.md`：阶段 3 出口的权威签署记录；本报告的 P0/P1 是代码设计评估意见，不修改其判定，也不重新开放已签署阶段。

***

## 9 修订与行动清单

状态已按 2026-12-02 的修复批次更新：A-1～A-7 已全部关闭。A-3 按 `D-19` 接受已知缺口，A-5 以“收窄声明 + 复制区清单执行点”关闭，不是补全断言；其余关闭项均附测试名或门禁输出。

| 编号 | 优先级 | 行动 | 验收 |
| --- | --- | --- | --- |
| B-0 ✅（`26a7918` + `c7cf293`） | P0 | 固化基线：提交或暂存 `modelgw` Transport、A-02 V1.1、config 注释与两份评估文档，记录 base commit | 干净 clone 可按记录复现 §7 的行号与结论 |
| A-1 ✅ | P0 | P0-1：结算失败按 I/O/冲突分流；启动扫描 `reserved`+`cost/meter`；`call_index` 从账本恢复；`Reserve` 复用校验内容 | 新增“结算写盘失败 + 重启”用例：不重复调用、不重复计量，`unknown` 不自动重试/退款 |
| A-2 ✅ | P0 | P0-3：`SpillProvider` 转发 `ProvideTurnCtx`，保持提供方 ID 与计量归因 | `spill_max_bytes>0` + 治理提供方的真实/假提供方回合通过，meter 恰一行 |
| A-3 ✅（裁决：不进 Bind，见 D-19） | P1 | P1-0（原 P0-2）：`Bind` 比较 `Quota/UserID`；是否改 `RequestID` 按 F-10 裁决 | `D-19` 裁决记录；`Quota/UserID` 不入 `Bind`、不升 `hbs/10`；残余风险列入 `T-4-000` 边界 |
| A-4 ✅（裁决：已派发照计，见 D-18） | P0 | P0-4：owner 裁决取消/计费口径 | 裁决记录 + 对应 `turn.go` 测试；不再出现“已计费但未派发”的未定义状态 |
| A-5 ✅（复制区清单进 CI；两条过度声明收回） | P1 | P1-6～P1-8：G-01 full、G-03 cover、G-04 终态表补齐执行点或删掉过度声明 | G-01 `ci` 增复制区清单检查；G-03/G-04 声明收窄并写明归属；G-01 `full` 仍为发布前手动项 |
| A-6 ✅ | P1 | P1-9～P1-11：配置 fsync、`run_id` fail closed、网络盘拒启 | 故障注入/路径用例通过 |
| A-7 ✅ | P1 | P1-1/P1-2 插件对齐底座与 LIFO；P1-4/P1-5 记忆写入与 Web 生产装配 | 四包均有真实使用点：摘要与装载/生命周期由底座判定，归因事实进审计链，账本演练在 G-12a 交叉（见 T-4-005 / T-4-006 证据） |

### 9.1 复跑命令

```sh
go test ./internal/harness/modelgw ./internal/harness/reservation ./internal/harness/wiring
go run ./tools/gate/g04_turn
go run ./tools/gate/g12_extension
RACE=1 sh tools/ci/check.sh
```

> `g01_contract` 的 full 模式需要 hornet-base 挂载；开发机至少跑一次 `-mode=full`，CI 保留 `-mode=ci`。

### 9.2 残余边界

* `D-19`：`Quota/UserID` 未绑定额；若审批回执跨进程/跨方使用，需重新评估。
* G-01 `full` 仍不在 CI；复制区逐字比对是发布前手动项。
* G-03/G-04 未补全断言，只收窄声明并写明归属。
* 插件账本两阶段提交、`UnloadOnly` 生产路径、运行事实流统一未做（T-4-006 边界）。
* 记忆写入无批次/幂等键；反思 `Settle` 属阶段 4；控制台 `sessions` 仍为 0。
* 真实模型 100 回合验收未关闭。
