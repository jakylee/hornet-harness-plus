# F-10 `hbs/9` 契约升级 — 实现说明

本目录是 F-10 的补丁与回归入口；设计裁决见 `docs/adr/A-01-startup-and-admission.md` §2.6。

## 修改面

| 文件 | 修改 |
| --- | --- |
| `internal/basecopy/l2/wire/resume.go` | `ProtoVersion` 由 `hbs/8` 升为 `hbs/9`；新增 `AppVersion = "0.1.0"` |
| `internal/basecopy/l2/wire/auth.go` | `BuildHello` 增加必填 `app_version` |
| `internal/basecopy/l2/wire/turn.go` | 新增 `ErrorBodyWithReason`；`ErrorBody` 保持旧形状 |

## 重放

```powershell
git apply patches/F-10-hbs9/patch.diff
go test ./patches/F-10-hbs9
```

补丁只覆盖 F-10 的行为差异；import 前缀改写由 `build/fork-manifest.json` 的 `import_rewrite` 描述，不属于 F-10 行为差异。
