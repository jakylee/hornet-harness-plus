# dist/ — 闭包装载目录（含阶段 1 样本闭包）

本目录是**运行时的闭包装载位**（规划 §5.4：`dist/<closure_id>/`）。除下列样本闭包与
本文件外，`dist/` 下的内容都是部署时生成或投放的产物，按 `.gitignore` 不入库。

## 入库范围

| 路径 | 性质 | 是否入库 |
| --- | --- | --- |
| `dist/README.md` | 来源登记与边界说明 | 是 |
| `dist/cl-82d6baa780985283/` | 阶段 1 门禁的固定样本闭包 | 是（`!dist/cl-*/`） |
| `dist/<其它 closure_id>/` | 部署时投放的闭包 | 否 |

样本必须入库的原因很直接：G-02 要跑一次真实的 echo 回合，而回合依赖闭包装载；
不随仓库带一份闭包，新克隆跑门禁会因为「没有闭包」而不是因为「链路坏了」失败。

## 来源登记

| 项 | 值 |
| --- | --- |
| 上游仓库 | `hornet-base`（Apache-2.0） |
| 上游路径 | `dist/cl-82d6baa780985283/`、`scenes/minimal-echo/` |
| 上游提交 | `cdba73d`（2026-11-28，`docs(v0.2.010)`） |
| 复制方式 | 整目录逐字复制，未做任何改写 |
| 复制日期 | 2026-12-01 |

逐字复制是为了让「差异为零」这件事可以被复核：任何对本目录样本的修改都属于新增分叉，
必须走 `fork-manifest` 登记（规划 F-10），不能就地改。

### 文件清单

`dist/cl-82d6baa780985283/`（6 个文件）：

| 文件 | 字节 |
| --- | --- |
| `closure.json` | 6358 |
| `closure.lock` | 1483 |
| `manifest.json` | 576 |
| `precompute.json` | 6572 |
| `blocks/manifest.json` | 2568 |
| `catalog/index.json` | 5224 |

`scenes/minimal-echo/`（4 个文件）：

| 文件 | 字节 |
| --- | --- |
| `blocks.json` | 2568 |
| `ir-schema.json` | 1557 |
| `alt-base/blocks.json` | 2674 |
| `alt-base/scene.json` | 2240 |

两个目录必须**成对**存在：`closure.lock` 里的块 `source` 指向
`scenes/minimal-echo/blocks.json#<id>`，只带 `dist/` 会在装载时找不到块源。

### 关键值

| 键 | 值 |
| --- | --- |
| `closure_id` | `cl-82d6baa780985283` |
| `scene_digest` | `sha256:82d6baa780985283337e5dd9de3669c2678ee98ca049b4ca436e3c877b7e71e3` |
| `settings.tools.allow` | `["echo.route"]` |
| 冷启动块 | `base.min.cfg`、`scene.minimal.echo`（2 块） |

`scene_digest` 与 `settings.tools.allow` 是运行期真实读取的两个值：前者给认证面做心跳比对，
后者是工具派发的允许面（装配处不另写常量，读不到即空表 fail-closed）。

## 边界

- **样本不是契约证据。** 闭包是协议无关的声明数据，它不携带 `hbs/8` 或 `hbs/9` 标记；
  契约一致性仍只由 `contract/vectors` 与 G-01 判定。样本只用于「有没有链路能跑通」。
- **不得当分发物。** 这是门禁夹具，不是可发布的闭包；升级闭包要重新从上游取并更新本表。
- **换样本要同步三处**：本文件的来源表、`build/gate-registry.json` 中 G-02 的说明（如有）、
  `.workmemory/tasks/` 下对应任务卡的证据段。
