# AGENTS.md — HornetHarness 入口

本文件只做入口，不承载规范正文。规范正文在 `docs/`，工作记忆在 `.workmemory/`。

## 阅读顺序

1. `项目规划方案.md` — 唯一设计事实源（L0）。
2. `docs/standards/engineering.md` — 文档、编码与工作记忆规范（L1）。
3. `docs/README.md` — 文档地图与阅读顺序。
4. `docs/adr/` — 架构决策记录（L2）；`docs/ops/` — 运维手册（L3）。
5. `.workmemory/MEMORY.md` — 项目长期记忆；`.workmemory/README.md` — 记忆与多 Agent 协作协议。

## 优先级

《项目规划方案》> `docs/standards/engineering.md` > 局部约定。

过程规范只约束写法、编码、记忆与提交，不是设计事实源；与规划方案冲突时以规划方案为准。

## 硬约束

* 设计事实只在 `项目规划方案.md` 定义，其他位置只引用章节号或编号。
* 契约基线是 `hbs/9`（规划 §3.3、F-10）；上游 `hbs/8` 与 DSH 只作复制来源，不构成契约源。
* 工作目录由 `--workdir` 在启动时解析，缺省 `~/.hornetharness/server` 或 `~/.hornetharness/client`（规划 §5.5）。
* 一次性材料只放 `temp-docs/`，不构成事实源，活文档不得引用。
* 工作记忆只放 `.workmemory/`；共享记忆文件只由 steward 持锁单写。
* 新代码与文档统一使用 Server / Client 术语；复制代码保留上游命名（D-16），F 修改内联并登记 `fork-manifest`；DSH 复制标注 `source: dsh`。

## 当前状态

* 规划方案：V0.16（2026-12-01）。
* 工程规范：V2.7（2026-12-01）。
* D-01～D-16 已由 owner 裁决关闭（D-06 Windows Server 优先；D-08 拓展层实现；D-16 保留上游命名）。
* 阶段 0 进行中：A-01～A-07 已由 owner 签署（accepted）；`hbs/9` 已重签并冻结（77 批次 / 1108 例）；`internal/basecopy/` 最小闭包已落盘；门禁 registry 已建；建议实施起始 2026-12-08（非承诺，见规划 §15）。
