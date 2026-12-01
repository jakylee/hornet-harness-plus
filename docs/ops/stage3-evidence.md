# 阶段 3 第一增量证据（T-3-001）

版本：V1.0（2026-12-01）

状态：生效。

范围：`T-3-001` 的交付清单与验收项逐条取证，覆盖模型治理层、F-02 准入点、审批回执、预占账本、G-04 / G-05 与只读对账。

依据：《项目规划方案》§6.2、§6.3、§6.5、§7、§14.2、§15 阶段 3；`docs/adr/A-01-startup-and-admission.md`、`A-02-model-governance.md`。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L1 | 首版：阶段 3 第一增量取证（G-04 / G-05 由 `planned` 转 `active`） |

***

## 1 交付清单与落点

| 交付 | 落点 | 判据 |
| --- | --- | --- |
| 提供方抽象与真实提供方 | `internal/harness/modelgw/provider.go`、`http.go` | OpenAI 兼容 `chat/completions`；错误按「未送达 / 明确失败 / 不确定」三分类 |
| 故障注入 | `internal/harness/modelgw/fake.go` | 七种脚本动作，调用计数可读，准入拒绝时计数不变 |
| 唯一调用入口 | `internal/harness/modelgw/governed.go` | 核验租约 → 审批 → 预占 → 调用 → 写计量 → 结算 / 退款 / unknown |
| F-02 准入点 | `internal/basecopy/l2/hubsvc/turn.go`（patch）、`admit_hook.go`（新增） | 插在 owner 解析之后、`recallMemory` 之前；拒绝落 `session/degraded`、回 `TypeError`、保住连接 |
| 审批回执 | `internal/harness/approvalref/approvalref.go` | 请求号按 A-02 公式派生；Ed25519 验签；动作 / provider / 模型 / 参数摘要 / 调用序号 / 额度绑定 |
| 预占账本 | `internal/harness/reservation/reservation.go` | `reserved → settled / refunded / unknown`，幂等、append + fsync、坏行拒开 |
| 准入策略 | `internal/harness/admission/admission.go` | 预算前置 → 令牌桶 → 租户配额 → 会话上限 → 回合级槽位租约 |
| 计量 | `internal/harness/modelgw/metersink.go` | 结算点写 `cost/meter`（先计量后 `settled`）；回合循环在治理提供方下跳过重复写入 |
| 只读对账 | `internal/harness/selfcheck/selfcheck.go` | IC-02 / IC-03 / IC-04 与 RC-01 / RC-03，只出清单不修补 |
| 门禁 | `tools/gate/g04_turn`、`tools/gate/g05_model` | 见 §3 |

## 2 验收项取证

| 验收 | 证据（可复跑命令） | 结果 |
| --- | --- | --- |
| 真实模型回合可完成，审计与计量可复算 | `go test ./internal/harness/modelgw/...`；`go run ./tools/gate/g05_model` | 通过：成功调用写一条 `cost/meter`，`settled` 与计量摘要一一对应 |
| 槽位满时提供方调用计数为 0 | `go run ./tools/gate/g05_model`（段三：`max_slots=1` + 慢提供方） | 通过：一成功一准入拒绝，调用计数 1 |
| 客户端收到 `CAPABILITY_UNAVAILABLE` 且不自动重试 | `go run ./tools/gate/g04_turn`（段一：`tenant_quota=1`） | 通过：`no_auto_replay=1`、`pending=0`，700 ms 内调用计数不变 |
| `reason=admission` 落在闭集 | `go test ./patches/F-02-admission/...` | 通过：`AdmitReject.WireReason` 只对 `CAPABILITY_UNAVAILABLE` 返回 `admission`，预算硬限不带 `reason` |
| 预占 — 结算幂等；replay 不重复扣配额 | `go run ./tools/gate/g04_turn`（段二：回拨 `next_seq` 重投同一 `intent_id`） | 通过：`turn/intent` 与 `turn/result` 条数不变、账本仍一条 `settled`、计量仍一行 |
| `unknown` 不自动重试或退款 | `go run ./tools/gate/g05_model`（段二：超时） | 通过：状态为 `unknown`、计量 0 行、600 ms 内无重试、差异清单给出人工裁决口径 |
| 回退有审批与预算证据 | `go run ./tools/gate/g05_model`（段一：主 `5xx`、备可用） | 通过：主 `refunded`、备 `settled` 且 `call_index=1`、两条回执请求号不同、`provider/fallback` 落链 |
| 同会话第二 intent 仍断连 | 既有 `G-02` / `G-03` 复跑 | 通过：准入点位于 `BeginTurn` 之后，未改变断连语义 |
| G-04 / G-05 本地与 CI 可复跑且无 Skip | `sh tools/ci/check.sh`；`.github/workflows/gates.yml` 的 `g04-turn` / `g05-model` | 通过：两门均无 `SKIP` 分支 |

## 3 门禁口径

* `G-04` 断言终态表第 1、4、6 条与「任何 `TypeError` 不自动重放」，并覆盖审批回执的验签、绑定与伪造拒绝，以及「已结算的 `intent_id` 重投不重复结算」。第 2、3、5、7、8、9 条属底座既有路径（`turn_id` 复用、用户自证、未结算续跑、取消派发前后、审计写失败），需要帧级构造才能端到端触发，本轮不在本门重复断言；其实现位置与既有证据见规划 §6.3、`docs/ops/stage1-exit-evidence.md`、`stage2-exit-evidence.md`。`build/gate-registry.json` 的 `covers` 已按实际断言改写，不保留未实现的措辞。
* `G-05` 断言「每次调用与回退的审批 / 预占 / 结算 / 退款」「`unknown` 对账」「槽位上限」三条，故障注入全部经脚本化提供方，生产路径不装它。

## 4 已知边界

1. **预算前置视图在内存**：审批端口的「已用额度」按进程内结算累计，进程重启后从 0 起算。金额真值仍在 `cost/meter`，阶段 4 的 RC-02 / RC-03 对账会从盘上重算；在此之前，预算硬限只保证「同一进程内不超支」。
2. **`approval_ref` 不外发**：回执只用于服务端治理链，客户端拿不到也不需要它；`hbs/9` 里受控派发的 `approval_ref` 是另一条通路（P15.2），本轮未改。
3. **`staticcheck` 在本机需 1.22 工具链**：钉死版本 `2024.1.1` 的 `x/tools` 无法在 Go 1.27 下编译，本地复跑用 `GOTOOLCHAIN=go1.22.12`；CI 固定 1.22，判据不变。
4. **`unknown` 的处置口径只有清单**：`selfcheck` 只输出差异与人工裁决建议，不做任何自动动作（§7 白名单修补属运维层，阶段 4 随 G-11 落地）。

## 5 复跑

```sh
gofmt -l cmd internal/harness patches tools
go vet ./...
staticcheck ./cmd/... ./internal/harness/... ./tools/... ./patches/...
go test ./internal/... ./cmd/... ./patches/...
go run ./tools/gate/g00_docs
go run ./tools/gate/g01_contract
go run ./tools/gate/g02_slice
go run ./tools/gate/g03_lifecycle
go run ./tools/gate/g04_turn
go run ./tools/gate/g05_model
```
