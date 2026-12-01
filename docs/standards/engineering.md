# HornetHarness 工程规范 — 文档、编码与工作记忆

版本：V3.0（2026-12-01）

状态：生效。本文件是**过程纪律**，不是设计文档，不构成设计事实源。

优先级：《项目规划方案》> 本文件 > 局部约定。与规划方案冲突时，一律以规划方案为准，并在同批修正本文件。

范围：本仓库全部 Go 代码、Markdown、`contract/`、`build/`、`patches/`、`deploy/`、提交信息与评审记录。

依据：《项目规划方案》§2.3、§4.5、§4.5.1、§5.3、§6.4、§12、§14（2026-12-01 快照）。
责任人：jakylee

变更记录：

| # | 日期 | 位置 | 类型 | 摘要 |
| --- | --- | --- | --- | --- |
| R1 | 2026-12-01 | 全文 | L1 | 首版：文档分层、引用、ADR、Go 编码、复制改名、提交与门禁纪律 |
| R2 | 2026-12-01 | 新增 §7 | L1 | 新增 Agent 工作记忆规范：位置、触发、格式、读写协议、维护归档、与方案/ADR 的关系；模板与检查清单顺延为 §8 / §9 |
| R3 | 2026-12-01 | 全文 | L1 | 规范正文迁入 `docs/standards/`，根 `AGENTS.md` 改为入口；工作记忆迁至 `.workmemory/`；新增多 Agent 任务认领、交接、单写者与冲突处理协议 |
| R4 | 2026-12-01 | §2.2、§3.8、§3.9、§5、§7、§9 | L1 | 与规划 V0.11 对齐：F 修改内联并登记 `fork-manifest`；TLS 身份口径改为沿用底座握手；多 Agent 协议标记为按需启用 |
| R5 | 2026-12-01 | §1.1、§3.9、§5.2 | L1 | 与规划 V0.12 对齐：契约基线改为 `hbs/9`；DSH 可直接复制改写；G-01 按 `hbs/9` 基线判定 |
| R6 | 2026-12-01 | §3.6 | L1 | 工作目录规则：`--workdir` 启动解析，缺省按形态取 `~/.hornetharness/server` 或 `~/.hornetharness/client` |
| R7 | 2026-12-01 | §3.6 | L1 | 工作目录与锁由 `init`/安装器创建，`run` 不创建；区分 user `0700`/`0600` 与 service root 管理 `0660` |
| R8 | 2026-12-01 | §3.9、§3.10、§5.2 | L1 | 与规划 V0.15 对齐：D-16 保留上游命名；新增 G-12 拓展层门禁与测试要求 |
| R9 | 2026-12-01 | §3.6 | L1 | 与 A-05、阶段 0 spike 对齐：Windows 以 `MoveFileEx(MOVEFILE_WRITE_THROUGH)` 替代目录 fsync |
| R10 | 2026-12-01 | §3.1 | L1 | 与 A-06 对齐：`internal/basecopy/` 未登记文件不执行本地 gofmt，字节以源快照为准 |
| R11 | 2026-12-01 | §5.1、§5.2 | L1 | 预检命令改为非复制区 `gofmt`（与 CI 同一条）；CI 分层补四门、`gofmt`、`go vet` 与构建，`staticcheck` 标注为待接入 |
| R12 | 2026-12-01 | §2.1、§2.2 | L1 | 入口文档去重：状态唯一出处改为 `README.md`，`AGENTS.md` 只留指针；§2.2 目录树按实际仓库重写（补 `tools/`、`contract/`、`build/`、`dist/`、`internal/`，`deploy/` 标注未建，示例换 F-04）；登记规则扩到 ADR 与 ops 索引 |
| R13 | 2026-12-01 | §2.3、§2.8、§3.4、§3.12、§4.1、§5、§7、§8.4、§9 | L2 | 按纪律检查报告补齐执行层：新增状态词表（§2.3.1）与责任人字段；新增允许降级清单（§3.4.1）与编码细则（§3.12）；type 词表补 `style`，提交信息由 `tools/ci/commit_lint.py` 校验；预检收成 `tools/ci/check.sh`，CI 补 `staticcheck` 与 `-race`；新增单 Agent / 协作两种运行模式（§7.0） |

***

## 1 总则

### 1.1 三条底线

任何代码、文档、提交都不得违反规划方案的三条不变约束：

1. **单一事实链**：审计只有 Server 单写；预占账本、去重索引、设备清单只是控制状态或派生视图。
2. **形态固定**：同一二进制按 `--server` 决定 Server / Client 形态，运行期不可切换；不带 `--server` 固定为 Client。
3. **契约冻结**：`hbs/9` 是本项目契约基线；首次冻结后帧、域标签、nonce、错误码语义不再变，新增语义只能经 `features[]` 或既有错误码的新 `reason`。相对 `hbs/8` 的差异只允许 `app_version` 与错误帧 `reason`，并登记在 F-10 差异清单。

### 1.2 规范用语

| 用语 | 含义 |
| --- | --- |
| 必须 / 禁止 | 强制项；违反即门禁失败或评审不通过 |
| 应当 / 不应 | 默认项；偏离必须在 PR 或 ADR 中说明理由 |
| 可以 | 允许项；不做不影响验收 |

禁止使用「尽量」「最好」「大概」「应该没问题」这类不可判定的表述。无法判定的规则不写进本文件。

### 1.3 文档与代码的关系

* 规划方案是设计事实源；代码是实现，不是事实源。代码与方案不一致时，先判定哪一方错，再同批修正，不允许长期漂移。
* 本文件只规定「怎么写、怎么改、怎么记、怎么提交」，不定义架构、契约与门禁判据；这些只在规划方案中定义。
* 一次性评估、草稿、临时分析一律放 `temp-docs/`，不构成事实源，活文档不得引用。

### 1.4 适用与豁免

* 适用于 owner、评审者与所有自动化代理。
* 豁免只能走 §6.2；不得豁免 §1.1 的三条底线。
* 本文件自身变更按 §6.3 执行。

***

## 2 文档规范

### 2.1 文档层级

| 层级 | 文档 | 角色 | 是否事实源 |
| --- | --- | --- | --- |
| 入口 | `AGENTS.md` | 短入口：只放指针、阅读顺序与优先级，不承载规范正文与状态 | 否 |
| L0 | `项目规划方案.md` | 设计规范：定位、契约、架构、门禁、阶段 | 是，唯一 |
| L1 | `docs/standards/engineering.md`（本文件） | 过程纪律：文档、编码、工作记忆、提交、评审 | 否 |
| L2 | `docs/adr/` | 架构决策记录，一 F 一 ADR 或跨领域主题；索引在 `docs/adr/README.md` | 否，受 L0 约束 |
| L3 | `docs/ops/`、`deploy/` | 运维手册、部署资产说明；索引在 `docs/ops/README.md` | 否，受 L0 约束 |
| L4 | `temp-docs/` | 一次性评估、草稿、临时产物 | 否，且不入库 |

规则：

* 活文档只放根入口或 `docs/`；`temp-docs/` 不得出现活文档。
* **状态只在 `README.md` 写一次**：入口、规范、ADR 与运维文档只引用它，不复写阶段进度、门禁 `active` 数与 CI 作业清单——重复维护必然漂移（2026-12-01 两次实例）。
* L2 只能解释与落地 L0，不得新增或放宽约束；与 L0 冲突即作废。
* L4 不得被 L0–L3 引用；需要长期保留的结论必须迁入 L2/L3，并在原处留指针。
* 同一事实只在一处定义，其余位置只引用章节号或编号，禁止复制数值、阈值与向量。
* `docs/README.md` 是文档地图与阅读顺序的唯一入口，新增活文档必须登记。

### 2.2 目录与命名

```
AGENTS.md                    # 入口：指针、优先级与硬约束；不放正文与状态
项目规划方案.md               # L0，唯一设计事实源
README.md                    # 仓库门面；「当前状态」的唯一出处
CHANGELOG.md                 # 版本条目，与 git tag、release.json 一致
release.json                 # 当前发布描述：版本、tag、契约代次、门禁与 CI 作业
SECURITY.md                  # 漏洞报告渠道与处置时限
Makefile                     # 便捷入口，只转发到 tools/ci/
.editorconfig                # 编辑器换行与缩进约定，配合 .gitattributes 的字节锁定
docs/
  README.md                  # 文档地图与阅读顺序
  standards/
    engineering.md           # L1，本文件
  adr/
    README.md                # ADR 索引、编号规则、模板
    A-01-startup-and-admission.md
    A-02-model-governance.md
  ops/
    README.md                # 运维文档与阶段证据索引
    lifecycle-and-locks.md
    stage2-exit-evidence.md
cmd/hornetharness/           # 唯一入口：参数解析、装配、退出码
internal/
  basecopy/                  # 复制区：LICENSE、COPY-RECORDS.json、l1/l2/l3/protocol
  harness/                   # 自研区：app、clientrt、config、devicecheck、health、instancelock
patches/
  F-04-durable-source/       # 每 F 一个目录
    patch.diff
    fork-manifest.json
    regression_test.go
contract/                    # 冻结基线、向量、conformance 产物
build/                       # 门禁挂载、registry、能力矩阵、禁词表
dist/                        # 闭包装载目录；cl-* 样本闭包随仓库入库（门禁夹具）
tools/
  gate/                      # 门禁可执行入口（g00～g12）
  ci/                        # 预检脚本与提交信息校验（非门禁编号）
  spike/                     # 一次性 spike 程序
.workmemory/                 # Agent 工作记忆，见 §7
deploy/                      # 阶段 5 交付，尚未创建
```

* 文件名小写，单词间用 `-`；Go 源文件用 `_` 仅限平台后缀与 `_test.go`。
* ADR 编号与 F 条目一一对应；跨领域主题可用 `A-1x` 续编，不得重排或回收。
* 目录名、包名、配置键统一使用 Server / Client 术语；复制代码按 §3.9 命名，不机械改名。
* 新增活文档只进 `docs/` 或根入口，必须在 `docs/README.md` 或对应索引（`docs/adr/README.md`、`docs/ops/README.md`）登记；`temp-docs/` 不得新增活文档。
* 树里标注「尚未创建」的目录只在对应阶段交付时出现；不得为未来阶段预建空目录（§3.2）。

### 2.3 文档头

每份 L0–L3 文档必须以元信息开头：

```
标题
版本：Vx.y（YYYY-MM-DD）
状态：<取自 §2.3.1 的词表，不写自由文本>
范围：本文覆盖与不覆盖的内容
依据：《项目规划方案》§x、D-xx、F-xx
责任人：<owner 或角色>
变更记录：R1 …（表格或短列表）
```

缺版本、缺状态、缺范围、缺责任人的文档不得进入评审。

#### 2.3.1 状态词表

状态是**可机械校验的枚举**，按文档类别取值；禁止写「阶段 0 已确认关闭」这类句子，判定细节写进正文或变更记录。

| 文档类别 | 取值 | 说明 |
| --- | --- | --- |
| 说明类：L1 规范、索引（`docs/README.md`、`docs/adr/README.md`、`docs/ops/README.md`）、运维手册 | `草案`、`生效`、`废弃` | 未完成不得标 `生效`；`废弃` 保留文件并注明替代者 |
| 决策类：ADR | `proposed`、`accepted`、`superseded` | 见 §2.5 |
| 证据类：阶段出口证据、准入确认、评审结论 | `accepted`、`rejected` | 括号内写判定人与日期，如 `accepted（owner 2026-12-01）` |
| 报告类：实施评判、完备性检查等分析产物 | `issued`、`superseded` | 只陈述结论，不代替签署 |

规则：

* 取值区分大小写，只用上表字面量；附加说明写在括号内，不得前置。
* 同一文档类别变更（例如把运维手册改成证据）时，状态按新类别词表重取，并在变更记录写明。
* G-00 校验状态行是否落在该类别词表内；落在之外即失败。
* 责任人负责时效：每个阶段收口时复核自己名下的 L1–L3 文档，过期内容同批修正并在变更记录留一行；复核动作不必改版本号，改内容才改。

### 2.4 引用规范

| 对象 | 写法 | 要求 |
| --- | --- | --- |
| 代码 | `hornet-base:internal/l2/hubsvc/hub.go:79-207` | 路径存在、行号在文件内、内容与描述一致 |
| 章节 | `《项目规划方案》§6.2` | 必须用固定别名与章节号，禁止「上文」「前面」 |
| 决策 | `D-11` | 只写编号、状态与指针，不复述默认值 |
| 分叉 | `F-04` | 必须能定位到 `patches/F-04-*/` |
| 门禁 | `G-05` | 必须能定位到 §14.2 的判据 |

* 引用别名（`hornet-base:`、`dsh:`）到本地快照路径的映射由 `build/gate-mount.json` 定义；未配置映射时引用校验不得判绿。
* 所有代码引用绑定快照日期；实施前重新核对参考仓库 HEAD。
* 禁止引用 `temp-docs/`、无法定位的文档名、上游包注释里的规范名。

### 2.5 ADR 结构

每份 ADR 必须包含：

1. 背景：要解决的问题与约束；
2. 决策：选了什么，一句话可判定；
3. 备选与取舍：至少一个被否方案及原因；
4. 后果：兼容性、性能、运维、迁移成本；
5. 验证：对应门禁、测试或实测方法；
6. 回滚：失败时如何退回；
7. 关联：F 号、D 号、G 号与相关章节。

状态只取 `proposed`、`accepted`、`superseded`（见 §2.3.1）。`superseded` 不删除，注明替代它的 ADR。

每新增一份 ADR 必须在 `docs/adr/README.md` 登记：编号、标题、状态、关联 F/D/G、日期。未登记的 ADR 视为草稿，不得作为评审依据。

### 2.6 变更分级

| 级别 | 典型改动 | 要求 |
| --- | --- | --- |
| L0 措辞 | 错别字、断句、表格对齐 | 直接改，变更记录留一行 |
| L1 口径 | 阈值口径、字段释义、引用、示例边界 | 改定义处 + 同批改全部引用 + 记录影响面 |
| L2 契约 | 字节布局、错误码语义、字段增删、向量 | 未冻结先补向量与门禁；已冻结按规划方案升协议版本 |
| L3 结构 | 拆章、并章、改编号 | owner 批准；编号只追加不重排 |

修订顺序固定：定位唯一事实源 → 列影响面 → 改定义 → 改引用 → 自检 → 记账。

### 2.7 写作规则

* 结论前置：每节第一段给结论或判定式，再给论证。
* 数值必须带口径：单位、窗口、分位（P50/P95/P99）、样本量、测量方法；裸数字视为缺陷。
* 表格只用于枚举与对照，单元格不写长段落；超过 40 字移入正文。
* 占位统一 `<...>` 或 `${...}`；示例必须标注「仅示例，非契约」。
* 图必须有编号与一句读法；图内术语与正文一致；ASCII 图只用于稳定拓扑。
* 不写路线图式空话、不可判定的形容词、与本项目无关的通用最佳实践。

### 2.8 G-00 文档自检

提交前至少自检：

1. 引用路径存在、行号在文件内；
2. 术语表禁词为零（新写内容不得使用 Hub/Node 指代形态）；
3. 编号唯一且已登记；
4. 表格列数一致；
5. 版本头、状态、范围、责任人齐全，状态落在 §2.3.1 词表内；
6. 无 `temp-docs/` 引用；
7. 登记覆盖：`docs/adr/A-*.md` 进 ADR 索引，`docs/ops/*.md` 进 ops 索引，其余 `docs/` 文档进 `docs/README.md`。

***

## 3 编码规范

### 3.1 工具链

* Go 语言版本以 `go.mod` 为准，**不高于 `hornet-base` 的 1.22**；本机可用更高工具链，但不得借新语法破坏与底座的复制兼容。
* 必须通过：`gofmt`、`go vet`、`staticcheck`、`go test -race ./...`。`internal/basecopy/` 未登记文件不执行本地 `gofmt`：其字节以源快照为准，重排会破坏 G-01 的逐字比对（A-06）；已登记 F 文件与全部自研代码必须通过 `gofmt`。
* 依赖最小化；`go.sum` 必须入库；新增依赖须核对许可证、维护状态与已知漏洞。
* 禁止引入第二套 HTTP / RPC / 日志 / 配置 / 指标框架；底座已有能力优先复用或接线。

### 3.2 目录与依赖

| 目录 | 规则 |
| --- | --- |
| `cmd/hornetharness/` | 唯一入口；只做参数解析、装配与退出码 |
| `internal/basecopy/` | 复制区；未登记分叉的文件只允许 import 路径、包名与 §3.9 术语改名；已登记 F 修改必须同批更新 `fork-manifest.json` |
| `internal/harness/` | 自研区；不得反向修改 basecopy |
| `patches/` | 每个 F 条目一个目录；含 diff、ADR、回归测试、`fork-manifest` |
| `contract/vectors/` | 只读校验清单；不得手改 |
| `build/` | 门禁挂载与能力矩阵；不作为定义处 |

* 依赖方向：`basecopy` 不得依赖 `harness`；`harness` 可依赖 `basecopy`；禁止循环依赖。
* 没有生产调用点的包不得创建；不为未来插件、选举、多 cell 预留空壳。
* 包名小写单词，不用下划线；平台差异用 `_unix.go` / `_windows.go`；测试用 `_test.go`。

### 3.3 命名与术语

* 导出标识符 PascalCase，未导出 camelCase；缩写统一：`ID`、`URL`、`TLS`、`RPC`、`HTTP`、`JSON`。
* 接口用 `-er`；错误变量 `ErrXxx`；构造函数 `NewXxx`；选项 `WithXxx`。
* 产品术语只用 Server / Client；新代码禁止用 Hub / Node 命名形态、字段、指标、目录。
* 引用上游代码时保留其真实符号（如 `nodeclient.Run`），并在注释中标注「上游符号」；本仓库落盘名称按 §3.9。
* 布尔变量用肯定语义（`enabled` 而非 `disabled`）；避免 `Manager`、`Helper`、`Util` 这类无信息后缀。

### 3.4 错误处理

* 禁止吞错：`Write`、`Sync`、`Close`、`Ack` 的错误必须返回或显式记录并降级；不得「只告警」后继续声称成功。
* 包装用 `fmt.Errorf("...: %w", err)`，保留 `errors.Is` / `errors.As` 链；错误信息带操作与对象，不带密钥、正文。
* 错误分类固定为：配置错误、认证 / 授权错误、可重试传输错误、不可重试业务错误、降级错误；禁止用字符串匹配判断类别。
* 禁止跨包 `panic`；`init` 只做常量与注册表校验；库代码不得 `os.Exit`。
* 对外错误必须能映射到规划方案 §6.4 的错误码表；禁止新增协议码，`reason` 取值必须在 ADR-01 登记。

#### 3.4.1 允许降级清单

只有下列五类可以丢弃错误，且必须紧贴语句写 `// best-effort: <理由>` 或让所在函数名以 `BestEffort` 结尾；清单之外的 `_ =` 一律视为缺陷，评审可直接打回。

| 类别 | 允许范围 | 留痕要求 |
| --- | --- | --- |
| 目录 fsync | 仅 Windows 无目录 fsync 的平台差异（A-05）；Linux 仍须真做 | 函数名 `syncDirBestEffort` 或注释引用 A-05 |
| 清理路径 | `defer` 里的 `Close` / `Remove`，失败不影响本次语义 | 注释写「清理失败不影响语义」 |
| HTTP 响应写 | 客户端可能已断开；状态码与错误已定 | 注释写「对端可能已断开」 |
| 收尾等待 | `Shutdown` 超时后强制关闭 | 注释写「超时后强制关闭」 |
| 便利副本 | 权威文件已原子落盘，副本仅方便查询 | 注释写明权威文件是哪一份 |

规则：

* 降级只允许「丢弃错误」，不允许「改变语义」：不得因降级把失败当成功返回。
* 新增一类降级须改本表并说明为什么不可返回；不改表就新增，等于绕过 §3.4。
* 非清单内的错误即使发生在 defer 里也要处理：`defer func() { if err := f.Close(); err != nil { … } }()`。

### 3.5 并发

* `context.Context` 作为第一个参数；所有阻塞调用必须可取消。
* 每个 goroutine 必须有明确退出路径；禁止无界队列、无界重试、无界缓冲。
* channel 必须有界；共享状态优先单写者；锁的获取顺序在包注释中写明。
* `go test -race` 必须通过；并发测试不得依赖 `time.Sleep` 碰运气。
* supervisor 只负责进程重启与信号转发，不承载业务状态；常驻 Client 一次进程生命周期只调用一次 `nodeclient.Run`。

### 3.6 持久化与 I/O

* 工作目录由启动参数 `--workdir` 解析一次，缺省 Server `~/.hornetharness/server`、Client `~/.hornetharness/client`；`~` 展开、相对路径按 CWD 解析后必须为绝对路径；配置 `data` 与之一致，否则拒启；运行期不得改变。
* 工作目录与锁文件由 `init` 或安装器创建，`run` 不创建；user 部署目录 `0700`、锁 `0600`，service 部署目录由 root 管理、锁 `0660`；缺失、符号链接或非普通文件即拒启。
* 写文件固定顺序：临时文件 → `fsync` → 原子 rename → 目录 `fsync`；权限 `0600`（文件）/ `0700`（目录）。Windows 不支持目录 fsync，以 `MoveFileEx(MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH)` 作为平台等价替代（A-05）；其他平台保留目录 fsync。
* 所有外部路径必须做 jail 与重解析检查；不信任配置、请求或环境变量传入的路径。
* 审计、账本、索引只经既有写路径落盘；禁止绕开 `factsink` / `audit` 直写。
* 读改写必须幂等；状态机转换必须可重放；失败保留现场，不删除证据。
* 网络目录、UNC、映射盘不得作为工作目录；检测到即拒启。

### 3.7 日志与指标

* 结构化 JSON；必带 `session`、`turn`、`mode`、`request_id`；`mode` 取 `server` / `client`。
* 不记正文、密钥、令牌、`user_sig`；设备指纹只进 `0600` 目录并按保留期删除。
* 错误日志必须带 `reason` 与可查询的拒绝类别；帧级日志只进运行日志，不进审计链。
* 指标前缀 `hornetharness_`，命名与 §12.1 一致；不得与 `telemetry` 的 `duration_ms` 重复换算。

### 3.8 安全

* 模型密钥只在 Server；Client 配置禁止出现该字段。
* TLS 不得关闭；服务器身份由底座握手 `hub_pub` / `hub_fp` 固定，客户端不持有客户端证书。`basecopy` 中底座原有的「TLS 只加密、证书链可按部署配置」行为不受本条约束；禁止新增第二条关闭校验的连接路径。
* 管理面只 bind loopback，非 loopback 来源一律拒绝。
* 外部输入必须校验长度、字符集与范围；命令、路径、环境变量使用白名单。
* 供应链：复制代码按 §3.9；许可证未核对的代码不得进入生产依赖，只能作为阅读参考。
* 日志、错误、指标不得泄露密钥、令牌、正文与设备指纹。

### 3.9 复制代码与命名

* 复制代码保留上游命名（D-16）：`hubsvc`、`nodeclient`、`hub.go` 等不改名；只有 `cmd/`、`internal/harness/` 与对外文档使用 Server / Client。
* 协议可见字面量（`hbs/9`、`features[]`、错误码、审计事件名、`cost/meter`、`meterwriter`、冻结向量）在任何层都不得改名。
* DSH 代码允许直接复制或改写：复制前核对许可证、记录源 HEAD/文件、标注 `source: dsh`，保留上游命名并由包装层适配到 `hbs/9`；不得把 DSH 的协议或账本当成本项目契约源。
* 禁止手工编辑 `basecopy`；除登记在 `fork-manifest.json` 的 F 修改外不得改动；F 修改直接内联到对应文件，并同批更新 ADR、回归测试与 `fork-manifest`。
* 复制记录必须写：源 HEAD、源文件、复制日期、目标路径、F 号、行为差异、回归、许可证结论、`fork-manifest`、`source`。

### 3.10 测试

* 表驱动优先；测试名 `TestXxx_场景`；断言失败信息包含输入与期望。
* 发布关键测试禁止 `t.Skip`；不得用改测试、放宽断言、删除用例来让门禁变绿。
* 必须覆盖：拒绝用例断言提供方调用计数为 0；启动失败断言 listener 未 `Serve`、锁已释放；outbox 的 Ack 写盘失败与进程重启；备份 Sync 失败与 manifest 篡改。
* 使用 fake provider 注入超时、限流、5xx、流中断与错误 usage；不得在测试中调用真实付费模型。
* Windows Server 优先完成真实多进程测试，随后 Linux Server + Windows/Linux Client；Windows 锁未通过 spike 时对应判据保持 `skeleton`。
* 拓展层测试覆盖插件构建期固定顺序与签名、`pluginledger` 装载 / 卸载、Web loopback / token / Origin、长期记忆 scope 与 forget cascade。
* golden 文件更新必须评审并说明差异；测试数据不得含真实密钥、令牌或用户正文。

### 3.11 性能

* 不在回合热路径做同步全量 I/O、全量对账或全量自检；对账与自检用独立协程并限速。
* 性能数字只引用规划方案 §8.2 的 P/M 列；M 列未锁定前不得对外承诺。
* 新增缓存必须有失效策略与内存上限；禁止无界 map 缓存。

### 3.12 细则

以下是易被「看情况」糊弄过去的点，一律定死：

| 主题 | 规则 |
| --- | --- |
| godoc | 导出标识符必须有注释，首句以标识符名开头；`internal/` 下导出的也要写 |
| 错误语言 | 面向用户的消息用中文，错误码与 `reason` 用英文；同一句里不混排 |
| `context` 值 | 只放请求域元数据（`request_id`、`session`、`turn`）；禁放配置、连接、业务对象 |
| 时间 | 一律 UTC；持久化用 RFC3339；时长用 `time.Duration`，不存本地时间 |
| 随机源 | 安全相关（`run_id`、nonce、密钥、令牌）必须 `crypto/rand`；`math/rand` 只允许用于测试与退避抖动 |
| 覆盖率 | 不设全局门槛；但门禁工具与 `clientrt` / `instancelock` / `devicecheck` 的核心分支必须有用例，新增分支未覆盖须在 PR 说明理由 |
| 基准 | 性能相关改动附 `go test -bench` 前后数据；只进报告，不进门禁 |

***

## 4 提交与评审

### 4.1 提交信息

格式：

```
type(scope): subject

body：动机、关键取舍、影响面
Refs: F-03, G-05, D-11
```

* `type`：`feat`、`fix`、`refactor`、`style`、`test`、`docs`、`chore`、`build`、`ci`、`revert`。
* `scope`：`server`、`client`、`modelgw`、`admission`、`backup`、`restore`、`selfcheck`、`basecopy`、`docs` 等。
* subject 用祈使句，不超过 72 字符；body 说明「为什么」而不是复述 diff。
* 一个提交只做一件事；禁止把格式化、重命名与逻辑修改混在一起。
* 禁止 `--no-verify`；钩子失败必须修根因。

校验：CI 的 `commit-lint` 作业对推送区间内每条提交校验 `type(scope): subject` 与 `Refs:` 尾行；`Merge` 与 `Revert` 提交按原样放行。规则与实现同源：词表改动必须同步改 `tools/ci/commit_lint.sh`，否则门禁按旧词表判。

### 4.1.1 提交信息示例

```
fix(health): readiness 在管理面 listen 之前置真，修 G-03 CI 红灯

管理面先 listen、后置真会留下 healthz 200 / readyz 503 的窗口。

Refs: G-03
```

### 4.2 分支与标签

* `main` 启用分支保护：禁止强推、禁止删除，PR 要求对协作者生效；仓库管理员可直推（2026-12-01 配置并实测，绕过记录由 GitHub 在推送回执中给出）。
* 推送模式：直推 `main` 为主（2026-12-01 裁决），完成后立即推送，不攒批；每笔提交仍按 §4.1 只做一件事，正文写清动机与影响面。
* 分支与 PR 保留给三类改动：跨多文件的架构性重写（如 F-04 回合循环）、需要完整评审记录的设计变更、协作者的贡献。
* 直推不得改写已推送历史（强推被保护规则禁止）；需要撤销时用 revert 提交，不用 reset 加强推。
* 远程唯一：`origin` = https://github.com/jakylee/hornet-harness-plus；本地与远程同名分支，不设第二条推送路径。
* 阶段收口打 tag：`vX.Y.Z`；标签与 `release.json`、`CHANGELOG` 一致。
* 回滚只回退发布指针，不改写历史；紧急修复直接提交 `fix(...)` 并补回归测试，需要评审时再开分支。

### 4.3 PR 要求

PR 描述必须包含：

1. 改了什么、为什么；
2. 关联编号（F / D / G）；
3. 影响的门禁与测试结果；
4. 文档与 ADR 是否同步；
5. 回滚方式。

评审通过条件：CI 全绿、无 `t.Skip` 新增、无未登记错误码、无第二事实源、文档同步。小型文档改动可单人评审，但 L2 契约变更必须双人。

### 4.4 版本

* 程序版本 `X.Y.Z`；同一 cell 内 Server 与 Client 允许差一个次版本。
* 升级顺序：先 Client、后 Server；回滚顺序相反。
* 防回滚：目标版本 ≥ 当前版本；`--allow-downgrade` 仅显式使用并留审计。

***

## 5 门禁与质量

### 5.1 本地预检

提交前必须运行（命令以 `build/gate-mount.json` 挂载为准）：

```
sh tools/ci/check.sh          # 格式、vet、staticcheck、单测、四门
RACE=1 sh tools/ci/check.sh   # 追加 -race（需 CGO 与 gcc）
```

等价的手工命令如下，脚本只是把它们收成一条，判据完全一致：

```
gofmt -l cmd internal/harness patches tools
go vet ./...
staticcheck ./cmd/... ./internal/harness/... ./tools/... ./patches/...
go test -race ./internal/... ./cmd/... ./patches/...
```

* `gofmt` 与 `staticcheck` 都只查非复制区：`internal/basecopy/` 的字节以源快照为准（§3.1、A-06），上游自身带 `U1000` / `ST1011` 告警，动它会破坏 G-01 的逐字比对。
* `-race` 以 CI（Linux）为准；Windows 开发机无 CGO 时用 `RACE=0`，但不得因此声称「并发已验证」。
* `staticcheck` 版本在 CI 钉死（`2024.1.1`）；升级工具等于改判据，须单独提交并在两侧复跑。

并按改动范围运行对应门禁：契约改动跑 G-01；回合 / 模型改动跑 G-04/G-05；拓展层改动跑 G-12；备份改动跑 G-06/G-07；自洽改动跑 G-11。

### 5.2 CI 分层

| 层 | 内容 | 对应门禁 |
| --- | --- | --- |
| fast | `gofmt`、`go vet`、`staticcheck`、`go test -race`、`go build` | G-00 |
| contract | `hbs/9` 基线向量零 diff、F-10 差异清单、未登记分叉文件逐字一致、`fork-manifest` 完整 | G-01（CI 跑 `-mode=ci` 离线判据） |
| integration | 真实 echo、形态装配、审计落盘、生命周期与实例锁 | G-02、G-03 |
| turn / model | 准入、审批、预占结算、槽位 | G-04、G-05 |
| extension | 插件、Web 控制台、长期记忆 | G-12 |
| ops | 备份、恢复、自洽、资源、安全、发布 | G-06 至 G-11 |
| commit | 推送区间内每条提交的 `type(scope)` 与 `Refs` | `tools/ci/commit_lint.py`（非门禁编号） |

### 5.3 禁止事项

* 禁止用 `t.Skip` 让发布关键测试变绿；
* 禁止降低门禁判据、删除断言、改测试数据绕过；
* 禁止新增未登记错误码或第二套协议帧；
* 禁止把索引、预占账本、设备清单当第二事实源；
* 禁止无 ADR 的 F 条目变更；
* 禁止在 `basecopy` 中夹带未登记的语义修改。

***

## 6 评审与豁免

### 6.1 角色

| 角色 | 职责 |
| --- | --- |
| owner | 裁决 D 项、批准 L3 与豁免、签署阶段出口 |
| reviewer | 独立评审契约、并发、安全与测试；不得评审自己作者的 PR |
| author | 保证规范自检、门禁全绿、文档同步 |

### 6.2 豁免

豁免必须同时满足：有 ADR、owner 批准、写明到期日与复核方式。不得豁免 §1.1 的三条底线与 §3.9 的协议字面量保护。

### 6.3 规范变更

* 本文件变更按 L1 处理：改定义处 + 同批改引用 + 记录影响面。
* 涉及编码强制项的变更（§3）需 owner 批准；涉及文档层级的变更（§2.1）按 L3 处理。
* 变更后必须重跑 G-00 自检，并在变更记录中登记。

***

## 7 Agent 工作记忆与多 Agent 协作

### 7.0 运行模式

本章有两套强度，按实际并发度选择，**必须在 `.workmemory/agents.md` 表头写明当前模式**。

| 模式 | 适用 | 要求 |
| --- | --- | --- |
| 单 Agent（默认） | 一个 Agent 独占工作区（当前仓库即此模式） | 共享文件由该 Agent 直写；仍必须写当日日志、任务卡与收口结论；不做 `inbox/` 提案与 `locks/` 加锁 |
| 协作 | 两个及以上 Agent 并发写同一工作区 | 启用 §7.3 单写者、§7.6 租约与 §7.7 锁；未持锁不得改共享文件 |

规则：

* 模式切换必须是一次写入 `agents.md` 的显式动作，并在当日日志留一行；不得「临时」在协作模式下免锁。
* 无论哪种模式，**结论必须落盘**：任务卡状态、交接段、当日日志三件不缺；缺了等于下一个会话要从头考古。
* 单 Agent 模式不是免责：共享文件仍只有一个来源，禁止「先写文件再补日志」变成常态。

### 7.1 定位与边界

工作记忆是「给下一个会话、下一个 Agent 的交接条」，不是事实源。事实源仍是《项目规划方案》、`docs/` 活文档、代码与门禁输出。

当前只有 `main` 一个 Agent（见 `.workmemory/agents.md`），任务卡、交接、锁与心跳协议按需启用；第二个 Agent 进场前只保留 `MEMORY.md` 与当日日志，避免空转的协作开销。

* 记忆只存结论、指针与失效条件；禁止复制契约值、阈值、向量或整段方案原文。
* 分工：一次性分析进 `temp-docs/`；可复用结论进 `.workmemory/`；影响架构的决策进 `docs/adr/`；长期活文档进 `docs/`。
* 记忆不得含密钥、令牌、`user_sig`、用户正文、设备指纹等敏感信息。
* 记忆与方案或代码冲突时，以方案或代码为准；立即修正记忆并记录修正原因。

### 7.2 唯一位置与目录

全部工作记忆只放仓库根目录的 `.workmemory/`，不得散落在仓库根目录、`docs/`、`temp-docs/` 或代码注释中。

```
.workmemory/
├─ README.md              # 本协议的入口与读写顺序
├─ MEMORY.md              # 长期记忆：稳定结论与指针（单写者，≤3000 字）
├─ index.md               # 记忆索引：主题、任务、最近更新
├─ agents.md              # Agent 注册表：id、角色、主机、状态、最后心跳
├─ decisions.md           # D-xx 状态与指针（不复述建议值）
├─ open-questions.md      # 未决问题：owner、影响、关闭条件
├─ tasks/
│  └─ <task-id>.md        # 任务卡：owner、status、lease、scope、refs
├─ handoffs/
│  └─ <task-id>.md        # 交接：done、next、blockers、files、refs
├─ sessions/
│  └─ <agent-id>/
│     └─ YYYY-MM-DD.md    # 单 Agent 当日日志，append-only
├─ inbox/
│  └─ <agent-id>-<ts>-<slug>.md   # 共享文件变更提案
├─ locks/
│  └─ <name>.lock         # 单写者锁
└─ archive/               # 30 天以上日志与已关闭任务
```

* `.workmemory/` 是项目记忆目录，不是临时缓存，禁止删除。
* `.workbuddy/` 是平台数据目录；其中只允许放指向 `.workmemory/` 的指针，不得再存事实。
* `MEMORY.md` 单次写入不超过 3000 字；超限先归并去重，必要时按主题拆到 `sessions/<agent-id>/` 或 `archive/`。
* 每个 Agent 每天一个日志文件；跨天任务在新日志写指针，不复制旧日志。

### 7.3 写入路径与单写者

| 文件 | 写入者 | 方式 |
| --- | --- | --- |
| `sessions/<agent-id>/YYYY-MM-DD.md` | 该 Agent 自己 | append-only，`O_APPEND` |
| `tasks/<task-id>.md` | 任务 owner | 原子创建 / 持有 `locks/task-<id>.lock` 后更新 |
| `handoffs/<task-id>.md` | 任务 owner 或交接者 | append-only，追加交接段 |
| `inbox/*.md` | 任意 Agent | 一次性文件，不覆盖他人 |
| `MEMORY.md`、`index.md`、`agents.md`、`decisions.md`、`open-questions.md` | 记忆管理员（steward） | 持 `locks/steward.lock` 后单写 |

规则：

* 普通 Agent 禁止直接编辑共享文件；需要新增结论时写 `inbox/` 提案，由 steward 在检查点折叠。
* steward 同一时刻只能有一个；持锁期间独占共享文件写权限，写完立即释放。
* 没有 steward 时，任一 Agent 可在任务收口时临时担任 steward，但必须先持锁并在 `agents.md` 记录本次代管。
* `inbox/` 提案必须包含：目标文件、操作（add / update / supersede）、内容、来源、关联编号；不得直接复制大段方案原文。

### 7.4 条目格式

每条至少包含：时间、Agent、任务、来源、结论、影响面、失效条件。

```
时间 | agent-id | task-id | 来源（owner / 方案§x / ADR / 实测 / 工具） | 结论（一句话、可执行） | 影响面 | 失效条件
```

日志用短横线列表，一项任务写 3–8 条，不写对话转录。示例仅示例，非契约：

* 2026-12-01 11:45 | main | T-001 | owner | 活文档迁入 `docs/`，记忆迁入 `.workmemory/` | 本文件 §2.1、§7.2；规划 §2.3 | 目录再次调整时复核

### 7.5 读写协议

**读**（按顺序）：

1. 根 `AGENTS.md` 入口；
2. `docs/standards/engineering.md`（本文件）与 `docs/README.md`；
3. `.workmemory/MEMORY.md`、`index.md`、`agents.md`；
4. 继续任务时读 `tasks/<task-id>.md` 与 `handoffs/<task-id>.md`；
5. 读自己最近的 `sessions/<agent-id>/` 日志；仅在交接需要时读其他 Agent 的日志。

无历史依赖的任务不读记忆，避免把旧结论带进新上下文。

**写**：

* 每完成一个可验证步骤，立即追加自己的当日日志；
* 任务结束时更新任务卡（status、lease）、写交接段，并向 `inbox/` 提交共享记忆提案；
* 跨会话稳定的结论由 steward 折叠进 `MEMORY.md`，日志中只留指针；
* 写入前先查 `index.md` 与 `MEMORY.md`，同一事实不重复写。

### 7.6 任务认领与交接

任务卡最小字段：

```
task_id: T-<stage>-<seq>
owner: <agent-id>
status: claimed | in_progress | blocked | done | abandoned
lease_until: <rfc3339 UTC>
scope: <一句话范围>
refs: F-xx, D-xx, G-xx
created_at: <rfc3339 UTC>
heartbeat_at: <rfc3339 UTC>
```

`task_id` 规则：`T-<stage>-<seq>`，如 `T-0-001`；阶段内递增，不复用。任务卡一任务一文件，文件名 `<task-id>.md`。

认领规则：

1. 以原子创建或 `locks/task-<id>.lock` 认领；已存在时先读 owner 与 `lease_until`。
2. 租约未过期：不得抢占，写 `inbox/` 说明或等待；需要协作时写交接段。
3. 租约过期且无心跳：可接管；接管前在任务卡追加 `takeover` 段，写明原 owner、时间、原因。
4. 心跳周期不超过租约的 1/3；长时间任务必须续租，不得靠「还在跑」口头声明。
5. 任务完成或放弃：更新 status，写 `handoffs/<task-id>.md`，释放锁；`done` 任务 30 天后归档。
6. 时间统一用 UTC；跨机时钟偏差超过 1 分钟时，接管前必须对照 `agents.md` 心跳与日志时间，偏差未消除不得判定租约过期。

交接段必须包含：目标、已完成、下一步、阻塞、涉及文件、关联编号、禁止触碰的范围。交接内容必须自包含，下一个 Agent 没有当前会话上下文。

### 7.7 并发控制与冲突处理

* 所有写操作必须原子：追加用 `O_APPEND`；重写用临时文件 → `fsync` → 原子 rename → 目录 `fsync`。
* 锁文件 `locks/<name>.lock` 记录 owner、pid、acquired_at、ttl；用 `O_CREAT|O_EXCL` 获取。
* 短写锁 TTL 30 秒；超过 5 分钟未释放视为陈旧锁，可持证据破除并在日志记录。
* 读不加锁，允许读到旧版本；关键决策前重新读一次共享文件。
* 冲突解决优先级：《项目规划方案》> ADR > 实测 / 门禁输出 > Agent 推断。
* 同一事实出现冲突：保留双方条目，标注来源与时间，由 steward 标记 `superseded` 并写裁决依据；禁止删除他人条目。
* 两个 Agent 同时认领同一任务：后到者不得覆盖任务卡；按 §7.6 等待或接管。
* 共享文件锁 30 秒内拿不到：写 `inbox/` 提案后继续工作，不阻塞任务。

### 7.8 多 Agent 角色与协作

| 角色 | 职责 | 写入范围 |
| --- | --- | --- |
| implementer | 编码、测试、修复 | 自己的 session、任务卡、交接、inbox |
| reviewer | 独立评审、复现问题 | 自己的 session、评审结论（交接或 inbox），不直接改被评审代码 |
| docs | 活文档、ADR、运维手册 | `docs/` 与自己的 session、inbox |
| steward | 折叠提案、解决冲突、归档、审计 | 共享记忆文件（持锁） |
| owner | 裁决 D 项、签署阶段出口 | 通过 steward 落盘，紧急时可持锁直接写并记录 |

协作规则：

* 每个 Agent 必须有唯一 `agent-id`，首次写入前在 `agents.md` 登记角色、主机、启动时间。
* 条目前缀写 `agent-id`，不使用含糊的「我」「刚才」。
* 一个任务同一时刻只有一个 owner；reviewer 对任务卡只读。
* 交接优先于口头约定：跨 Agent 的上下文转移只认 `handoffs/` 与任务卡。
* 发现他人结论有误：写 `inbox/` 纠错提案并附证据，不直接改写他人日志。
* 多 Agent 共用工作区时，代码文件按 §4 的提交纪律协作；记忆文件按本节单写者协议协作。

### 7.9 维护、归档与审计

* 日志 append-only，不改写历史；纠错用新条目说明，不删除旧条目。
* 超过 30 天的日志由 steward 按主题归并进 `MEMORY.md`，原文件移入 `archive/`；删除需 owner 确认。
* 每个阶段收口做一次记忆审计：清理失效条目、修正断链指针、关闭过期任务、归档孤立交接。
* `MEMORY.md` 保持精炼；超过 3000 字时先归并去重，仍超限则按主题拆分并在 `index.md` 登记。
* `archive/` 保留决策、事故、门禁结论；只归档过程性日志，不归档事实源。

### 7.10 与方案、ADR、门禁的关系

* D-xx 的权威表在规划方案 §19；记忆只记状态与指针，不复述建议值。
* F-xx 的权威说明在 `patches/F-xx/adr.md` 或 `docs/adr/A-xx-*.md`；记忆只记「已落地 / 待办」与指针。
* 门禁结论以 CI 与门禁输出为准；记忆只记「某日某门禁通过 / 失败及原因」。
* 记忆不替代 ADR、`docs/` 活文档，也不替代阶段出口签署记录。

***

## 8 模板

### 8.1 ADR 模板

```
# A-xx 标题

状态：proposed | accepted | superseded
日期：YYYY-MM-DD
关联：F-xx、D-xx、G-xx、《项目规划方案》§x

## 背景
## 决策
## 备选与取舍
## 后果
## 验证
## 回滚
```

### 8.2 复制记录模板

```
源仓库：hornet-base
源 HEAD：<sha>
快照日期：YYYY-MM-DD
源文件 → 目标文件：
  internal/l2/hubsvc/hub.go → internal/basecopy/l2/hubsvc/hub.go
F 号：F-01
行为差异：无 / 见 patch.diff
source：base | dsh
fork-manifest：fork-manifest.json
回归测试：regression_test.go
许可证核对：<结论>
```

### 8.3 PR 模板

```
## 改动
## 原因
## 关联
Refs: F-xx, G-xx, D-xx
## 门禁与测试
## 文档 / ADR
## 回滚
```

### 8.4 文档头模板

```
# 标题
版本：Vx.y（YYYY-MM-DD）
状态：<§2.3.1 词表值>
范围：
依据：
责任人：
变更记录：
```

### 8.5 任务卡模板

```
task_id: T-<stage>-<seq>
owner: <agent-id>
status: claimed | in_progress | blocked | done | abandoned
lease_until: <rfc3339 UTC>
scope: <一句话范围>
refs: F-xx, D-xx, G-xx
created_at: <rfc3339>
heartbeat_at: <rfc3339>
```

### 8.6 交接模板

```
task_id:
from: <agent-id>
to: <agent-id | unassigned>
status:
done:
next:
blockers:
files:
refs:
do_not_touch:
```

### 8.7 记忆提案模板

```
target: MEMORY.md | index.md | agents.md | decisions.md | open-questions.md
op: add | update | supersede
agent: <agent-id>
ts: <rfc3339>
source: owner | 方案§x | ADR | 实测 | 工具
refs: F-xx, D-xx, G-xx
content: <一句话结论或状态变更>
invalidation: <失效条件>
evidence: <指针，不复制正文>
```

***

## 9 检查清单

### 9.1 文档

* [ ] 版本、状态、范围、依据、责任人、变更记录齐全；
* [ ] 状态取值落在 §2.3.1 词表内，没有自由文本；
* [ ] 引用路径与行号可解析；
* [ ] 无 Hub/Node 形态旧称（上游引用与历史记录除外）；
* [ ] 编号唯一、未重排；
* [ ] 表格列数一致；
* [ ] 无 `temp-docs/` 引用；
* [ ] 已登记：`A-*` 进 ADR 索引，`docs/ops/*` 进 ops 索引，其余 `docs/` 文档进 `docs/README.md`。

### 9.2 编码

* [ ] `gofmt`、`go vet`、`staticcheck`（非复制区）、`go test -race` 通过；
* [ ] 错误已包装且未吞掉 `Write` / `Sync` / `Ack`；允许降级处有 `best-effort:` 标记（§3.4.1）；
* [ ] `context` 首参、goroutine 有退出路径、channel 有界；
* [ ] 路径 jail、权限 `0600` / `0700`、原子写顺序正确；
* [ ] 日志脱敏，指标前缀与命名符合 §12.1；
* [ ] 复制代码保留上游命名，协议字面量未被改名；有 `fork-manifest` 与 `source` 记录；
* [ ] 测试无新增 `t.Skip`，拒绝用例断言提供方计数为 0。

### 9.3 提交

* [ ] `type(scope): subject` 格式正确；
* [ ] body 说明动机与影响面；
* [ ] `Refs` 关联 F / D / G；
* [ ] 未使用 `--no-verify`；
* [ ] 文档、ADR、门禁同步更新。

### 9.4 工作记忆与多 Agent

* [ ] 记忆只写在 `.workmemory/`，未散落到根目录、`docs/` 或代码注释；
* [ ] 当日日志已追加，条目含时间、agent-id、task-id、来源、结论、影响面；
* [ ] 跨会话稳定结论已经 `inbox/` 提案由 steward 折叠进 `MEMORY.md`，未复制契约值或方案原文；
* [ ] 无密钥、令牌、`user_sig`、用户正文与设备指纹；
* [ ] 指针可解析，与方案或代码冲突处已修正并注明原因；
* [ ] 任务卡 owner、status、lease 与交接段完整；过期任务已接管或归档；
* [ ] 共享文件只由 steward 持锁写入，未出现并发直改；
* [ ] 超过 30 天的日志已归并或归档，`MEMORY.md` 未超 3000 字。

***

（本文件为过程纪律，最终解释以《项目规划方案》为准。）
