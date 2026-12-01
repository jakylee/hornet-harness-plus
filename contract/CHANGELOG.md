# 字节契约变更日志（`hbs/9`）

> 本文件只记字节级口径变更的时间线：字段、根算法、标签、nonce、错误码语义。
> 口径文本以《项目规划方案》§3.3、§6.4、§13 与 `docs/adr/A-01-startup-and-admission.md` 为定义处；本文件不复制定义，也不得成为第二定义处。
> 冻结后任何变更须升协议代次；不得原地修改已冻结字节。

## 代次

| 代次 | 时间 | 内容 |
| --- | --- | --- |
| `hbs/9` | 2026-12-01 | 首次冻结：`ProtoVersion` 升 `hbs/9`；hello 增加必填 `app_version`；错误帧扩为 `{code, reason?}`；域分离标签字节不变；77 批次 / 1108 例向量重签 |
| `hbs/8` | 2026-11-28 | 上游快照代次；只作复制来源与对照，不构成本项目契约源 |

## [v0.1.000] - 2026-12-01

`hbs/9` 首版冻结。相对 `hbs/8` 只允许三项差异：

1. 协议标识常量 `ProtoVersion` 由 `hbs/8` 升为 `hbs/9`，作用于 hello 与 resume 的 `proto`；
2. hello 增加必填 `app_version`，严格 `MAJOR.MINOR.PATCH`，进入握手签名材料；
3. 错误帧由 `{"code"}` 扩为 `{"code", "reason"?}`，`reason` 闭集为 `admission`、`backup_drain`、`version`、`provider_failed`。

未变：域分离标签字节、`resume` / `resume/ok` 字段集、签名标签、KDF 标签、错误码枚举、`features[]` 协商语义。

状态：frozen（owner 签署 2026-12-01）。`contract/freeze-baseline.json` 已记录 77 批次 / 1108 例的全量 `vector_sha256`；`face_digest` 已于 2026-12-01 补齐为七面 A/B conformance 摘要（产物 `contract/conformance/A.json`、`B.json` 逐字复制自 `hornet-base@cdba73d`，G-01 从 cases 独立重算并三方比对）。
