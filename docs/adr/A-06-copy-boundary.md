# A-06 复制边界、补丁内联、`fork-manifest`、上游冻结与 DSH 来源

版本：V1.0（2026-12-01）

状态：accepted

签署：owner，2026-12-01。

范围：`internal/basecopy/` 纯复制区、`patches/` 补丁区、`internal/harness/` 自研区的边界；复制记录、`fork-manifest` 结构与 G-01 判定；上游代码冻结与 re-sync；`hornet-base`（Apache-2.0）与 DSH（MIT）的许可结论；`git subtree` 备选。不覆盖具体包清单（由规模报告给出）。

依据：《项目规划方案》§4.2–§4.5.1、§5.2–§5.4、§14.2；D-12、D-16；C-01–C-06、F-01–F-10；G-01。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L2 | 首版：三区边界、manifest 结构、双来源许可与 subtree 裁决条件 |

***

## 1 背景

底座关键包在 `internal/` 下，Go 的 internal 规则使外部模块无法 import；复制闭包或整仓并入是仅有的两条路。D-16 已裁决复制代码保留上游命名，G-01 改为逐字哈希比对。与此同时，九处 F 修改必须能重放、能定位、能在上游升级时重新应用。若没有统一的 manifest 与判定算法，"零 diff"与"已登记分叉"会互相矛盾。

## 2 决策

### 2.1 三区边界

| 区 | 目录 | 允许 | 禁止 |
| --- | --- | --- | --- |
| 纯复制区 | `internal/basecopy/` | 保留上游命名；只改 import 路径与 `hbs/9` 适配所需的最小改动；未登记文件逐字一致 | 任何未登记的行为修改；机械改名 |
| 补丁区 | `patches/` | 每个 F 一个目录：`patch.diff`、`adr.md`、`regression_test.go`、`fork-manifest.json` | 构建期叠加层；只存在于文档中的"隐含补丁" |
| 自研区 | `internal/harness/` | 自由设计；可依赖 `basecopy` | 反向修改纯复制区；循环依赖 |

* F 修改一律内联到 `internal/basecopy` 对应文件，文件随即移出纯复制集合。
* 未登记文件不得改动；必须改时先立 F 号与 ADR。
* 纯复制区不执行本地 `gofmt`：上游字节是 G-01 的比对锚点，重排会被判为漂移。已登记 F 文件与 `internal/harness/` 按工程规范格式化。
* `cmd/` 整体不入复制区；单入口 `cmd/hornetharness` 由 S-01 重写。
* 不恢复 `rename-map.json` 机制（D-16）。

### 2.2 复制记录

每份复制记录必须写：

| 字段 | 内容 |
| --- | --- |
| `source` | `base` 或 `dsh` |
| `repo` | `hornet-base` 或 `deepseek-harness` |
| `head` | 源提交；DSH 无 `.git` 时写快照标识 |
| `source_path` | 上游路径 |
| `target_path` | 本仓库路径 |
| `copied_at` | 日期 |
| `f_item` | 未修改写 `—`；已修改写 F 号 |
| `behavior_diff` | 行为差异；零 diff 写 `none` |
| `regression` | 回归测试路径 |
| `license` | 许可结论 |
| `manifest` | `fork-manifest.json` 路径；未修改写 `—` |

已核对来源：

* `hornet-base`：Apache-2.0；快照 HEAD `cdba73dca5fbff16c9d2415a48546fb34f3073f5`（2026-11-28），设计快照日期 2026-11-30。复制时保留 `LICENSE` 与 `NOTICE`（若存在）。
* DSH：MIT；本地为 2026-11-03 快照，目录无 `.git`，按 `deepseek-harness-master` 快照标识记录。复制时保留版权与许可声明；`THIRD_PARTY_NOTICES.md` 不整体复制，按实际引入的模块登记。

### 2.3 `fork-manifest` 结构

每个 F 一个 `patches/<F>/fork-manifest.json`：

```json
{
  "schema": "hornet-fork-manifest/1",
  "fork": "F-01",
  "adr": "docs/adr/A-01-startup-and-admission.md",
  "source": {
    "repo": "hornet-base",
    "head": "cdba73dca5fbff16c9d2415a48546fb34f3073f5",
    "snapshot": "2026-11-30",
    "license": "Apache-2.0"
  },
  "files": [
    {
      "target": "internal/basecopy/l2/hubsvc/hub.go",
      "source": "internal/l2/hubsvc/hub.go",
      "change": "启动顺序：写链与治理就绪后再 listener/Serve",
      "regression": "patches/F-01-startup-order/regression_test.go"
    }
  ],
  "replay": "patches/F-01-startup-order/patch.diff",
  "notes": "仅示例，非契约"
}
```

`build/fork-manifest.json` 汇总全部 F 的 manifest 路径与文件清单，供 G-01 与规模报告使用。

### 2.4 G-01 判定算法

1. 读 `build/fork-manifest.json`；缺失即失败。
2. 对 `internal/basecopy/` 每个文件：
   * 不在任何 manifest：先按 `build/fork-manifest.json` 的 `import_rewrite` 做唯一一次 import 前缀替换，再与源快照文件逐字哈希比对；除该替换外不得归一化。
   * 在某个 manifest：检查该 F 的 `patch.diff` 可重放、`regression_test.go` 通过、manifest 字段完整；任一缺失即失败。
3. 对 `contract/vectors`：与 `hbs/9` 冻结基线逐字节比对；差异清单只允许 `ProtoVersion`、hello `app_version`、错误帧 `reason`。
4. 两步分开输出：对 `hbs/8` 快照的比对证明未改路径未漂移；对 `hbs/9` 冻结清单的比对证明新契约自身一致。
5. 不允许用归一化、忽略空白或改名映射绕过逐字比对。

### 2.5 上游冻结与 re-sync

* 三层实施期间 `hornet-base` 固定在上述快照，不接受上游变更。
* 确需升级时：整包重复制 → 重放全部 patch → 跑契约向量与 G-01/G-02 → 记录差异。
* 契约不随上游 re-sync：`hbs/9` 只在本仓库演进。
* DSH 复制以模块为单位，不整仓并入；每个模块记录源路径与许可。

### 2.6 DSH 可复制模块清单

DSH 根许可为 MIT（Copyright (c) 2026 DeepSeek）；`vendor/` 下的 Cordis 及其基础库同为 MIT。复制时逐模块保留版权与许可声明，只引入实际使用的模块，不整仓并入，不整体复制 `THIRD_PARTY_NOTICES.md`。

| 模块 | 源路径（快照 2026-11-03） | 复制范围 | 许可结论 |
| --- | --- | --- | --- |
| Preset 静态配置解析 | `packages/preset/agent-preset-registry/src/definition.ts` | 只复制静态配置解析；不引入 Cordis 作用域与热更新 | MIT；仅静态部分 |
| Session v4 事件源 | `packages/core/session/src/types.ts`、`packages/session/session-format/src/chain.ts` | append-only 事件源、迁移链、torn-tail 修复；适配本项目事实链 | MIT |
| Spill 本地写入 | `packages/spill/spill-local/src/store.ts` | 随机名、`0700`、`wx` / `0600`、完整写入；按 S-07 硬化 | MIT |
| 工具执行流水线 | `packages/core/tools/src/pipeline.ts` | `prepare → dispatch → complete` 与取消清理；适配 capability / approval / ports | MIT |
| 提供方注册与退避 | `packages/llm/llm/src/index.ts`、`packages/llm/llm-retry/src/index.ts` | 原子路由替换、计量、按提供方退避；由 `modelgw` 包装 | MIT |
| Session reference | `packages/context/session-reference/src/index.ts` | 显式 `sessionId` 精确读取与预算裁剪；不构成长期记忆编排 | MIT |
| 动态 loader | `vendor/loader/src/config/entry.ts` | **后置，不复制**：涉及配置变更重启与自卸载持久化 | MIT；本阶段不引入 |
| 测试工装 | `packages/test-support/llm-mock-server/src/index.ts`、`.github/workflows/sandbox.yml` | 脚本化 LLM 故障服务器、真实 sandbox 矩阵、禁止自跳过 | MIT |

依赖按其各自许可处理；未核对许可的模块只能作为阅读参考，不得进入生产依赖。

### 2.7 `git subtree` 备选

默认采用复制闭包。阶段 0 实测：Walking Skeleton 闭包 57 个包 / 133 个非测试 Go 文件 / 27,011 行；Server + Client 入口闭包 71 个包 / 148 个文件 / 30,998 行。规模未触发改选。

仅在以下任一条件成立时改选 `git subtree` 整仓并入：

* 两次 re-sync 演练中任一次 patch 重放失败；
* F 改动面超过最小闭包文件数的 20%；
* 拓展层新增依赖使闭包超过 120 个包，或超过 60,000 行 Go（不含测试）。

规模报告口径：按 `go list ./...` 的包清单计数，剔除 `.box-agent-scratch` 副本；行数按非测试 Go 文件统计；F 改动面按 manifest 的去重文件数统计。裁决在阶段 0 出口完成，写入本 ADR 的签署记录。

## 3 备选与取舍

| 备选 | 结论 | 理由 |
| --- | --- | --- |
| 直接 `require` 底座模块 | 否 | 关键包在 `internal/`，外部模块不可 import |
| 整仓 `git subtree` 立即并入 | 否（备选） | 先以最小闭包控制体积；规模报告后再裁决 |
| 保留 `rename-map` 机械改名 | 否 | D-16 已裁决保留上游命名；改名会让逐字比对失效 |
| 手工复制、无 manifest | 否 | 无法区分"未改"与"忘登记"，G-01 不可判定 |
| 构建期叠加补丁层 | 否 | 运行产物与源码不一致，排障困难 |
| 整体复制 DSH 的 `THIRD_PARTY_NOTICES.md` | 否 | 只登记实际引入的模块，避免无关许可声明 |

## 4 后果

* 复制区可逐字比对，re-sync 只重复制 + 重放 patch。
* 每个 F 需要维护 diff、回归与 manifest，短期成本上升；长期可判定。
* Apache-2.0 与 MIT 均允许复制与再分发，但必须保留版权与许可声明；发布包需附第三方声明。
* 若规模报告触发 subtree，三区规则需重写，G-01 的逐字比对范围随之变化。

## 5 验证

| 门禁 / 测试 | 判据 |
| --- | --- |
| G-01 | manifest 缺失失败；未登记文件按 `import_rewrite` 归一后逐字一致；已登记 patch 可重放且回归通过；`hbs/9` 差异仅三项 |
| 规模报告 | 包数、文件数、行数、F 改动面可复算 |
| 许可检查 | 每个复制模块有许可结论；发布包含声明 |
| re-sync 演练 | 重复制 + 重放 patch + 向量 + G-01/G-02 全通过 |

## 6 回滚

* 单个 F 回滚：撤销该 F 的 patch 与 manifest 条目，恢复源文件逐字副本，重跑 G-01。
* 整体回滚：删除 `internal/basecopy/` 与 `patches/` 后按源快照重新复制；不得保留半登记状态。
* 若改选 subtree，需保留本 ADR 作为 `superseded` 记录，并新建对应 ADR。

## 7 关联

* 复制：C-01–C-06；分叉：F-01–F-10；自研：S-01–S-14。
* 决策：D-12、D-16。
* 门禁：G-01。
* 章节：《项目规划方案》§4.2–§4.5.1、§5.2–§5.4、§14.2。
* 其他 ADR：A-01（`hbs/9` 差异清单）、A-07（拓展层复用包）。
