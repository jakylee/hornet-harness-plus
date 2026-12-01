# HornetHarness 文档地图

版本：V1.1（2026-12-01）

状态：生效。

范围：`docs/` 下活文档的入口、分类、阅读顺序与登记规则；不定义设计与契约。

依据：《项目规划方案》§2.3；`docs/standards/engineering.md` §2.1–§2.6。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L1 | 首版：建立 docs 入口、分层与登记规则 |
| R2 | 2026-12-01 | L1 | 分层状态由「建设中 / 规划中」改为「生效」，与已登记的 ADR 与运维文档一致 |

***

## 1 文档分层

| 层级 | 路径 | 角色 | 状态 |
| --- | --- | --- | --- |
| 入口 | `AGENTS.md` | 阅读顺序、优先级与硬约束指针 | 生效 |
| L0 | `项目规划方案.md` | 唯一设计事实源 | 生效 |
| L1 | `docs/standards/engineering.md` | 文档、编码与工作记忆规范 | 生效 |
| L2 | `docs/adr/` | 架构决策记录，索引见 `docs/adr/README.md` | 生效 |
| L3 | `docs/ops/` | 运维手册与阶段出口证据，索引见 `docs/ops/README.md` | 生效 |
| L4 | `temp-docs/` | 一次性材料，不入库、不被引用 | 非文档 |

## 2 阅读顺序

1. `AGENTS.md` — 入口与优先级；
2. `项目规划方案.md` — 设计事实；
3. `docs/standards/engineering.md` — 写法、编码、记忆与提交规则；
4. `docs/adr/README.md` — 已决与待决架构决策；
5. `docs/ops/README.md` — 备份、恢复、发布与运维；
6. `.workmemory/README.md` — 工作记忆与多 Agent 协作。

## 3 登记规则

* 新增活文档必须在本文第 1 节登记；未登记的文档视为草稿。
* 设计事实只在 `项目规划方案.md` 定义，其他文档只引用章节号或编号。
* 一次性评估、草稿与临时产物只放 `temp-docs/`，不得进入 `docs/`。
* ADR 新增或状态变更时，同步更新 `docs/adr/README.md`。
* 运维手册新增或废弃时，同步更新 `docs/ops/README.md`。
