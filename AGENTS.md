# AGENTS.md — HornetHarness 入口

版本：V1.3（2026-12-01）

本文件只做入口，不承载规范正文，也不承载当前状态。规范正文在 `docs/`，工作记忆在 `.workmemory/`，状态在 `README.md`。

## 阅读顺序

1. `项目规划方案.md` — 唯一设计事实源（L0）。
2. `docs/standards/engineering.md` — 文档、编码与工作记忆规范（L1）。
3. `docs/README.md` — 文档地图与阅读顺序。
4. `docs/adr/` — 架构决策记录（L2）；`docs/ops/` — 运维手册与阶段证据（L3）。
5. `README.md`「当前状态」— 版本、阶段、门禁与 CI 的唯一现状表。
6. `.workmemory/MEMORY.md` — 项目长期记忆；`.workmemory/README.md` — 记忆与多 Agent 协作协议。

## 优先级

《项目规划方案》> `docs/standards/engineering.md` > 局部约定。

过程规范只约束写法、编码、记忆与提交，不是设计事实源；与规划方案冲突时以规划方案为准。

## 硬约束

* 设计事实只在 `项目规划方案.md` 定义，其他位置只引用章节号或编号。
* 契约基线是 `hbs/9`（规划 §3.3、F-10）；上游 `hbs/8` 与 DSH 只作复制来源，不构成契约源。
* 工作目录由 `--workdir` 在启动时解析，缺省 `~/.hornetharness/server` 或 `~/.hornetharness/client`（规划 §5.5）。
* 一次性材料只放 `temp-docs/`，不构成事实源，活文档不得引用。
* 工作记忆只放 `.workmemory/`；共享记忆文件只由 steward 持锁单写（单人仓库按规范 §7 的单 Agent 模式执行）。
* 新代码与文档统一使用 Server / Client 术语；复制代码保留上游命名（D-16），F 修改内联并登记 `fork-manifest`；DSH 复制标注 `source: dsh`。

## 状态指针

状态不在此处复写：版本、阶段进度、门禁与 CI 现状一律看 `README.md`「当前状态」；任务与交接看 `.workmemory/index.md`。

此前的重复维护让本文件两次落后于事实（阶段 2 关闭后仍写「下一阶段开工前先看遗留」，而遗留已分配完毕），因此改为单向指针：状态只在一处写，其余位置只指过去。
