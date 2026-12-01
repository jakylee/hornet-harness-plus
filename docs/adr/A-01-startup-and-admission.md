# A-01 启动顺序、准入检查点、终态表、错误码与 `hbs/9` 契约升级

版本：V1.0（2026-12-01）

状态：accepted

签署：owner，2026-12-01。`hbs/9` 已按 77 批次 / 1108 例重签并冻结；`face_digest` 于 2026-12-01 补齐（七面 A/B conformance，产物入库 `contract/conformance/`）。

范围：F-01 启动顺序、F-02 唯一准入检查点、回合终态表、错误码与 `reason` 闭集、F-10 的 `hbs/9` 首次冻结口径与向量重签步骤。不覆盖模型治理内部状态机（A-02）、队列实现（A-03）、实例锁实现（A-04）与备份格式（A-05）。

依据：《项目规划方案》§5.5、§5.6、§6.1–§6.4、§6.6、§13、§14.2、§15；D-11、D-12、D-15；F-01、F-02、F-10。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L2 | 首版：启动顺序、准入点、九条终态、错误码与 `hbs/9` 冻结候选 |

***

## 1 背景

底座把启动、准入、错误回执三件事分散在 `hubsvc`、`nodeclient` 与 `wire` 中，且存在四个与本项目约束不符的事实：

1. Server 先 `net.Listen` 再进入可写状态，写链故障可能在已监听后才暴露（F-01）；
2. 回合链路没有独立准入点，限速与配额无处落（F-02）；
3. 错误回执只有 `code`，无法区分"过载"与"维护暂停"等同类拒绝（F-10、D-11）；
4. hello 不带程序版本，Server 无法在握手阶段拒绝不兼容 Client（F-10）。

本 ADR 把四件事一次钉死，并给出 `hbs/9` 相对 `hbs/8` 的封闭差异清单。冻结后，新增语义只能走 `features[]` 或既有错误码的新 `reason`。

## 2 决策

### 2.1 Server 启动顺序（F-01）

固定顺序，任一步失败即拒启；失败时不得 `Serve`、不得写业务数据、不得留下实例锁。

| # | 步骤 | 就绪条件 | 失败动作 |
| --- | --- | --- | --- |
| 1 | 解析 `--server`、`--workdir` 与配置 | 形态为 Server；`--workdir` 解析为绝对路径；`cell`、`server_id`、模型、审批 / 预算、`admin_listen` 齐备 | 退出码非 0，打印缺失项 |
| 2 | 校验工作目录布局与锁存在 | 目录存在、属主 / 权限符合部署模型、布局为 Server、`server.lock` 是普通文件 | 提示先执行 `hornetharness init`；拒启 |
| 3 | 校验配置 `data` 与工作目录一致 | 两者为同一绝对路径 | 拒启 |
| 4 | 校验 TLS、`closure_id`、`min_client_version` | TLS 可用；`min_client_version` 若出现必须是合法 `X.Y.Z` | 拒启 |
| 5 | 设备自检 | 自检项全部通过；只探测锁，不取锁 | 拒启 |
| 6 | 原子保存设备清单并 fsync | 临时文件 → fsync → rename → 目录 fsync 全部成功 | 拒启 |
| 7 | 取 `<workdir>/server.lock` | 独占成功且实体校验通过 | 第二实例拒启，不降级为 Client |
| 8 | 打开工作目录、审计、会话索引、回合账本 | 写句柄可用 | 释放锁并拒启 |
| 9 | 验证写链与耐久组件 | 审计、索引、账本 `Sync` 成功 | 释放锁并拒启 |
| 10 | 装载闭包、能力面、审批、预算、治理组件 | 全部装载成功 | 释放锁并拒启 |
| 11 | 启动 `admission`、`modelgw`、备份协调器、`adminapi` | 内部就绪 | 释放锁并拒启 |
| 12 | listener + TLS + `Serve` | 绑定成功 | 释放锁并拒启 |
| 13 | 进入 readiness | 写链、身份、治理、管理面均就绪 | readiness 失败，不接受业务 |

规则：

* 第 9 步之前不得创建 listener；第 12 步之前不得 `Serve`。
* 第 7 步之后任何失败必须先释放锁再退出；第 12 步之后失败走排空流程（A-04）。
* 设备清单只记录非敏感信息；保存失败不降级为"仅告警"。

### 2.2 Client 启动顺序

| # | 步骤 | 就绪条件 | 失败动作 |
| --- | --- | --- | --- |
| 1 | 解析缺省形态、`--workdir` 与配置 | 形态为 Client；`cell`、`client_id`、Server 地址、`hub_fp`、`outbox_dir` 齐备 | 拒启；提示"若本意是 Server，请加 `--server`" |
| 2 | 校验工作目录布局与锁存在 | 目录存在、布局为 Client、`client.lock` 是普通文件 | 提示先执行 `init`；拒启 |
| 3 | 设备自检 | 自检通过；只探测锁 | 拒启 |
| 4 | 原子保存设备清单并 fsync | 全部成功 | 拒启 |
| 5 | 取 `<workdir>/client.lock` | 独占成功且实体校验通过 | 第二实例拒启 |
| 6 | 打开 outbox、正文存储、结果缓存 | 写句柄可用 | 释放锁并拒启 |
| 7 | 恢复 `run.json` 与队列 | `run_id`、`next_seq` 可读且单调 | 释放锁并拒启 |
| 8 | 建立 TLS 出站连接 | 握手与 `hub_fp` 校验可用 | 进入有界退避重连 |
| 9 | 调用一次 `nodeclient.Run` | 队列驱动循环启动 | 返回即退出，由 supervisor 重启 |
| 10 | 进入连接 / 重连状态 | — | — |

规则：

* Client 不建立任何业务入站监听；不读 Server 数据目录；不持模型密钥。
* `Run` 在一次进程生命周期内只调用一次；supervisor 只重启进程并加载同一份持久状态。
* 缺 Server 地址或 `hub_fp` 是配置错误，不得进入空转。

### 2.3 唯一准入检查点（F-02）

位置固定为 `hornet-base:internal/l2/hubsvc/turn.go` 的 owner 解析（731–734）之后、`recallMemory`（737）之前。检查顺序：

1. 令牌桶（租户 / 设备速率）；
2. 租户配额；
3. 会话上限；
4. `TryAcquireTurnSlot` 取得回合级槽位租约 `lease{turn_id, slot_id, expires}`。

约束：

* 不放在 `BeginTurn` 之前：否则同会话第二 intent 会被误判为过载。
* 不放在用户自证之前：否则重放 / 续跑可绕过验签。
* 不放在 `RunTurn` 之后：否则拒绝发生在回合内，产生未定义终态。
* 已结算 replay 在 `Recall` 分支返回，不经过准入，不重复扣配额。
* 拒绝时写 `session/degraded`、发 `TypeError`、保留连接；不写幂等记录、不计费。
* `lease` 随 `ctx` 传入 `RunTurn` 与 `modelgw`；回退调用复用同一回合 lease，但每次调用重新核验审批与预占（A-02）。
* 拒绝用例必须断言提供方调用计数为 0。

### 2.4 回合终态表

| # | 触发 | 时点 | 审计 | 幂等记录 | 计费 | 连接 | 可重发 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | 限速 / 租户配额 / 会话上限 / 槽位满 | 准入点 | `session/degraded` + `TypeError` | 不写 | 不计 | 保留 | 可同 `intent_id`；Client 不自动重放 |
| 2 | `turn_id` 被他人占用 | 693–699 | `session/degraded` + `TypeError` | 不写 | 不计 | 保留 | 否，需新 `turn_id` |
| 3 | 用户自证失败 | 707–712 | 降级事实 + `TypeError` | 不写 | 不计 | 单次保留；连续失败按底座退避断连 | 修正后；不得自动重放 |
| 4 | 已结算 replay | 717–724 | 不新增事件 | 命中已有 `settled` | 不重复计 | 保留 | 不重发 |
| 5 | 未结算续跑 | 726–728 | 沿用原 `turn_id` | 命中 `pending` | 正常计 | 保留 | — |
| 6 | 提供方失败 | 762–763 | `BAD_INTENT` 拒 | 预占转 `refunded`；无法证明转 `unknown` | 退款 | 断连（底座语义） | 新连接新 `turn_id`；不得自动重放 |
| 7 | 取消（派发前） | `settleCanceled` | `turn_canceled` | 结算取消 | 不计 | 保留 | — |
| 8 | 取消（派发后） | 同上 | `turn_canceled` + 动作已执行事实 | 记录 | 不计 | 保留 | — |
| 9 | 审计写失败 | 任一处 | `AUDIT_DEGRADED` | 已写事实保留 | 不计 | 断连并拒绝后续写 | 修复后 |

规则：不存在"回合内拒绝"，也不存在"半成功"终态；回合开始后的失败只能落到 6、7、8、9。

客户端重放规则：任何 `TypeError` 都是终局，`clientrt` 必须出队或标记 `no_auto_replay`；`reason` 不参与重放决定。

### 2.5 错误码与 `reason` 闭集

| 场景 | 码 | `reason` | 连接 | 客户端行为 |
| --- | --- | --- | --- | --- |
| 租户配额 / 预算硬限 | `BUDGET_HARD_STOP` | 无 | 保留 | 不自动重试 |
| 会话上限 / 模型槽位满 | `CAPABILITY_UNAVAILABLE` | `admission` | 保留 | 不得自动重试 |
| 备份暂停接入 | `CAPABILITY_UNAVAILABLE` | `backup_drain` | 保留 | 不自动重试 |
| 程序版本低于 `min_client_version` | `AUTH_FAILED` | `version` | 断开 | 升级后重连 |
| 提供方失败 | `BAD_INTENT` | `provider_failed` | 断开 | 不自动重试 |
| Client 队列满 | `SESSION_OUTBOX_FULL` | 无 | 保留 | 提示用户，不自动重试 |
| `turn_id` 复用 / 请求非法 / 编排失败 | `BAD_INTENT` | 无 | 视分支 | 不重试 |
| 自证失败 | `AUTH_FAILED` / `AUTHZ_CROSS_USER` | 无 | 视次数 | 修正后重试 |

`reason` 闭集（`hbs/9` 首冻）：`admission`、`backup_drain`、`version`、`provider_failed`。冻结后只追加，不重排、不复用旧值。禁止用 `PROTO_LIMIT_EXCEEDED` 表示过载，禁止用 `SESSION_OUTBOX_FULL` 表示队列以外的事，禁止新增协议码。

握手阶段对外码统一 `AUTH_FAILED`；`CAPABILITY_UNAVAILABLE` 只用于已建立会话内的准入与维护拒绝。

### 2.6 `hbs/9` 首次冻结清单（F-10）

`hbs/9` 相对 `hbs/8` 的差异只允许以下三项：

| # | 对象 | `hbs/8` | `hbs/9` | 说明 |
| --- | --- | --- | --- | --- |
| 1 | 协议标识常量 | `ProtoVersion = "hbs/8"` | `ProtoVersion = "hbs/9"` | 同时作用于 hello `proto` 与 resume `proto`；是版本一致性唯一判据源 |
| 2 | hello | 无 `app_version` | 增加必填 `app_version`（严格 `X.Y.Z`） | 整个 hello 进入签名材料，故该字段自动受签名保护 |
| 3 | 错误帧 | `{"code": string}` | `{"code": string, "reason"?: string}` | `reason` 可选；出现时必须在 2.5 的闭集内 |

域分离标签（`hbs/8|<域>|` 字节）**保持不变**：它们是域分隔符，不是版本展示位。这样 G-01 的差异清单仍可收敛为三项，不扩散到全部标签与批次。`hbs/9` 向量以本冻结清单为唯一比对锚点。

`app_version` 与 `min_client_version`：

* 只接受严格 `MAJOR.MINOR.PATCH`：三段十进制、无前导零、无预发布与构建元数据；
* 比较按数值三元组字典序；
* hello 缺失或格式非法 → `AUTH_FAILED` + `reason=version`；
* Server 配置中的 `min_client_version` 非法 → 拒启；
* `min_client_version` 缺省表示不限制；
* `resume` 不携带程序版本，形状与字段集不变，仍严格拒绝未知字段。

握手插入点（F-10）：

* 固定为 `hornet-base:internal/l2/hubsvc/auth.go` 的 hello `proto` 检查（462）之后、`reg.Authenticate`（477）之前；
* 版本检查先于设备注册表：版本不是凭据，不需要先查注册表；
* `reason=version` 落入审计，且不计入设备退避（与 `resume_proto_mismatch` 同口径），避免升级期重连风暴；
* 拒绝后连接断开；Client 只能升级后重连，没有可退路径。

### 2.7 向量重签步骤

1. 在复制闭包或临时副本内把 `ProtoVersion` 改为 `hbs/9`，在 hello 构造器加入 `app_version`，在错误回执构造器加入可选 `reason`；
2. 固定 seed，运行 `go run ./tools/gen_catalog --emit-vectors` 重生成全部批次；
3. 运行 `--check`，确认生成式用例与向量逐字节一致；
4. 对每个批次文件计算 `sha256`，写入 `contract/freeze-baseline.json` 的 `vector_sha256`；
5. 复核七面摘要（`contract`、`frame`、`heartbeat`、`inproc`、`jcs`、`roots`、`signature`）；
6. 在 `contract/CHANGELOG.md` 写入 `hbs/9` 首条记录；
7. owner 签署后冻结；冻结后任何字节变化只能升代次。

在哈希未产出前，`contract/freeze-baseline.json` 保持候选态，G-01 不得判绿。

## 3 备选与取舍

| 备选 | 结论 | 理由 |
| --- | --- | --- |
| 程序版本用 `features[]` 令牌（`client.prog-X.Y.Z`） | 否 | V0.11 已评估；令牌是可选、未知忽略，无法承担强制下界，且语义藏在字符串里 |
| 版本放在 resume 而不是 hello | 否 | resume 只在重连时出现；首次连接无法拒绝；且会扩大 resume 的严格字段集 |
| 错误帧一律带 `reason`（必填） | 否 | 必填会强迫所有既有拒绝点补值，扩大差异面；可选键在缺省时保持旧字节形状 |
| 域分离标签同步翻为 `hbs/9` | 否 | 会把差异扩散到全部标签与批次，违反"仅三项"的可判定约束 |
| 把准入放在 `BeginTurn` 之前 | 否 | 同会话第二 intent 会被误判为过载，破坏底座断连语义 |
| 把准入放在 `RunTurn` 之后 | 否 | 拒绝发生在回合内，产生"已开始却被拒"的未定义终态 |

## 4 后果

* 旧 Client（`proto=hbs/8` 或缺 `app_version`）在握手第一天即被拒；升级顺序必须 Client 先行，回滚顺序相反。
* 所有握手向量与签名材料因 hello 变化而重签；`resume` 向量仅因 `proto` 常量变化而重签。
* 审计新增 `reason=version` 事件，可在升级期定位版本拒绝，但不得据此做设备退避。
* `ErrorBody` 的调用点不强制补 `reason`；只有 2.5 表中的场景写 `reason`，其余保持旧形状。
* 启动顺序把"可写"前移到 listener 之前，冷启动时间略增，但换来写链故障不对外暴露。
* 准入点把配额与槽位统一到一处，后续模型治理只消费 lease，不再另设第二检查点。

## 5 验证

| 门禁 / 测试 | 判据 |
| --- | --- |
| G-00 | 本 ADR 已登记；引用路径存在；术语禁词为零 |
| G-01 | `hbs/9` 向量零 diff；差异清单仅三项；未登记文件逐字一致 |
| G-02 | 真实 echo 回合；写链未就绪不 `Serve`；Client 不初始化 Server 侧组件 |
| G-03 | 第二实例拒启；锁删除 / 替换拒启；形态与工作目录一致；`app_version` 拒绝路径命中 |
| 版本用例 | 低于 `min_client_version` 返回 `AUTH_FAILED` + `reason=version` 并落审计；不计设备退避 |
| 对准入用例 | 拒绝时提供方调用计数为 0；连接保留；不写幂等记录 |
| 终态用例 | 九条出口逐条命中；不存在回合内拒绝或半成功 |
| 重放用例 | 任何 `TypeError` 后 `clientrt` 不自动重放 |

## 6 回滚

* 冻结签署前：允许修改本 ADR 与 `hbs/9` 候选清单，但必须同批更新 `contract/` 候选与任务卡。
* 冻结签署后：不得回退到 `hbs/8` 混跑；需要变更只能升代次（`hbs/10`）并重签向量。
* 启动顺序与准入点属于代码行为，可按 F 号回滚补丁；回滚后对应门禁降为 `skeleton`，不得宣称通过。
* 若 owner 不批准冻结，阶段 1 不得以 `hbs/9` 名义实现，需回到 A-01 修订。

## 7 关联

* 分叉：F-01、F-02、F-10。
* 决策：D-11、D-12、D-15。
* 门禁：G-00、G-01、G-02、G-03。
* 章节：《项目规划方案》§5.5、§5.6、§6.1–§6.4、§6.6、§13、§14.2、§15。
* 其他 ADR：A-02（lease 与审批）、A-03（队列与重放）、A-04（退出与锁）、A-05（Sync 与备份）。
