# `hbs/9` 契约变更清单（已冻结）

版本：V0.1（2026-12-01）

状态：frozen（owner 签署 2026-12-01；向量重签与哈希已入库）。

范围：`hbs/9` 相对 `hbs/8` 的字节级差异、未变不变量、受影响向量、重签步骤与冻结产物。定义处为《项目规划方案》§3.3、§6.4、§13 与 `docs/adr/A-01-startup-and-admission.md`；本文件只登记变更清单，不另立契约定义。

依据：F-10、D-11、D-12；G-01。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L2 | 首版候选：三项差异与重签运行手册 |
| R2 | 2026-12-01 | L2 | owner 签署变更清单；状态转 approved，冻结待向量重签 |
| R3 | 2026-12-01 | L2 | 向量重签完成：77 批次 / 1108 例；全量哈希入库，状态转 frozen |

***

## 1 差异清单

只允许以下三项；出现第四项即拒绝冻结。

| # | 对象 | `hbs/8` | `hbs/9` | 字节影响 |
| --- | --- | --- | --- | --- |
| 1 | 协议标识常量 | `ProtoVersion = "hbs/8"` | `ProtoVersion = "hbs/9"` | hello `proto`、resume `proto` 的字符串值改变；所有含 `proto` 的签名材料改变 |
| 2 | hello | 无 `app_version` | 增加必填 `app_version`（严格 `X.Y.Z`） | hello 对象多一个键；hello 进入 challenge / auth / welcome 签名材料，相关签名与 transcript 改变 |
| 3 | 错误帧 | `{"code": string}` | `{"code": string, "reason"?: string}` | 仅在需要区分拒绝原因时多一个可选键；缺省时字节与 `hbs/8` 同形 |

### 1.1 `app_version` 口径

* 只接受严格 `MAJOR.MINOR.PATCH`：三段十进制、无前导零、无预发布与构建元数据。
* 比较按数值三元组字典序。
* hello 缺失或格式非法 → `AUTH_FAILED` + `reason=version`。
* Server 配置 `min_client_version` 非法 → 拒启；缺省表示不限制。
* `resume` 不携带程序版本，形状与字段集不变，仍严格拒绝未知字段。
* 版本检查插入点：hello `proto` 检查之后、`reg.Authenticate` 之前；`reason=version` 落审计且不计设备退避。

### 1.2 错误帧 `reason` 闭集

`admission`、`backup_drain`、`version`、`provider_failed`。冻结后只追加，不重排、不复用旧值。`reason` 可选；缺省时错误帧仍为 `{"code": ...}`。

## 2 未变不变量

以下字节与语义在 `hbs/9` 保持不变：

* 帧头、`kind` 枚举、`flags`、`sid_tag` 算法与长度；
* 域分离标签字节（`hbs/8|<域>|`）——它们是域分隔符，不是版本展示位；
* `resume` / `resume/ok` 字段集与严格解析；
* 签名标签 `hbs-challenge`、`hbs-auth`、`hbs-welcome`、`hbs-rekey`、`hbs-resume`；
* KDF 展开标签、空集域标签；
* 错误码枚举本身（不新增协议码）；
* `features[]` 协商语义（缺省不出现、未知忽略）。

## 3 受影响向量

预期涉及含 hello、`proto`、错误回执的批次：

| 批次 | 影响点 |
| --- | --- |
| `handshake/signature.json` | hello 增加 `app_version`，challenge / auth / welcome 签名与 transcript 重算 |
| `handshake/negative.json` | `proto` 与版本拒绝用例 |
| `handshake/orchestration.json` | 握手编排与拒绝原因 |
| `frame/payload.json` | 错误帧可选 `reason` |
| `inproc/assembly.json` | hello / 错误帧在进程内装配 |
| `contract/freeze.json` | 冻结清单自身引用 `hbs/9` 与计数 |
| `contract/catalog-root.json`、`composition-root.json`、`session-contract-root.json` | 若输入包含 `proto` 或 hello 摘要则重算 |
| `security/profiles.json` | 若用例包含 hello 或错误回执则重算 |

最终受影响批次与用例数必须以重签后的逐文件 diff 为准；本表是预期集合，不作为计数依据。

实际重签结果（2026-12-01）：77 批次 / 1108 例；`handshake/signature.json` 的 hello 含 `proto: hbs/9` 与 `app_version: 0.1.0`，`handshake/rekeyresume.json` 的 `proto` 为 `hbs/9`；`gen_catalog --check` 通过。全量哈希见 `contract/freeze-baseline.json`。

## 4 重签运行手册

前置：在复制闭包或临时副本内执行，不修改 `hornet-base` 快照；固定 seed；不得手写向量值。

1. 把 `ProtoVersion` 改为 `hbs/9`（落点：`internal/l2/wire/resume.go` 的常量；复制后路径按 `internal/basecopy/`）。
2. hello 构造器加入必填 `app_version`；确保整个 hello 进入签名材料。
3. 错误回执构造器加入可选 `reason`；缺省不写键。
4. 运行生成器：`go run ./tools/gen_catalog --emit-vectors`。
5. 运行校验：`go run ./tools/gen_catalog --check`；要求生成式用例与写入向量逐字节一致。
6. 逐文件计算 `sha256`，填入 `contract/freeze-baseline.json` 的 `vector_sha256`。
7. 复核七面摘要：`contract`、`frame`、`heartbeat`、`inproc`、`jcs`、`roots`、`signature`；不一致即停止。
8. 在 `contract/CHANGELOG.md` 写入 `hbs/9` 记录。
9. owner 签署 `contract/freeze-baseline.json` 的 `frozen_at` 与 `status: frozen`。
10. 冻结后任何字节变化只能升代次，不得原地修改。

## 5 冻结产物

| 产物 | 内容 |
| --- | --- |
| `contract/vectors/**` | 重签后的全部批次 |
| `contract/freeze-baseline.json` | `protocol: hbs/9`、全部向量哈希、七面摘要、计数、冻结时间 |
| `contract/CHANGELOG.md` | `hbs/9` 首条记录 |
| `build/gate-mount.json` | 别名映射与快照 HEAD |
| `docs/adr/A-01-startup-and-admission.md` | 差异清单与判定依据 |

## 6 G-01 两步判定

1. 对 `hbs/8` 快照：证明未改路径未漂移——未登记文件逐字哈希一致，已登记文件 patch 可重放。
2. 对 `hbs/9` 冻结清单：证明新契约自身一致——向量零 diff、差异仅三项、七面摘要匹配。

缺任一清单或任一哈希未填，G-01 不得判绿。
