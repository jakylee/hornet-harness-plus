# 阶段 1 出口证据（Walking Skeleton）

版本：V1.3（2026-12-01）

状态：accepted（owner 签署 2026-12-01）

范围：对照《项目规划方案》§15 阶段 1 的九条出口条件，逐条给出可复跑的证据与结论。owner 已于 2026-12-01 签署出口，阶段 1 关闭；阶段 2 自本文件签署之日起开工。
责任人：jakylee

## 一、出口条件逐条判定

| 出口条件（§15） | 证据 | 结论 |
| --- | --- | --- |
| 真客户端完成 echo | `tools/gate/g02_slice` 起 Server、跑 `app.RunClient`，得 `turn/result` 与正文 `echo:gate echo` | 通过 |
| `turn/intent` 与 `turn/result` 可对账 | 同一门禁解析 `audit.ndjson` 全行，`prev_hash` 连续，四类事件齐（`session/authenticated`、`turn/intent`、`turn/result`、`session/disconnected`） | 通过 |
| `hbs/9` 基线向量零 diff | `tools/gate/g01_contract` 校验 77 批次 / 1108 例全量 `vector_sha256` 与差异清单三项 | 通过 |
| 同一二进制分别以 Server / Client 启动 | G-02 构建 `cmd/hornetharness` 二进制，用同一二进制起 CLI Server 与 CLI Client，完成 `echo:cli echo`；`version` 输出 `hbs/9` | 通过 |
| 工作目录缺省与形态一致 | `config.ResolveWorkdir` 缺省取 `~/.hornetharness/server` 或 `~/.hornetharness/client`；门禁与单测覆盖缺省解析与布局分叉 | 通过 |
| `run` 在缺失工作目录或锁时拒启并提示 `init` | 退出码 3；单测覆盖缺目录、缺锁、形态冲突三条路径 | 通过 |
| Client 无入站业务监听 | G-02 用只接受不回包的 dummy server 把 Client 留在握手等待态，`listeningTCP(pid)` 在 800ms 采样窗口内断言该 PID 无 `LISTEN`；同时保留 `config.Init` 不建 `data` / `keys` 的目录断言 | 通过 |
| 写链未就绪时不 `Serve` | `app.RunServer` 先打开审计 / 索引 / 账本，再 `hubsvc.Start`；G-02 注入损坏 `audit.ndjson`，断言 `RunServer` 返回错误且目标地址无监听 | 通过 |
| 索引 / 账本 Sync 失败阻止可写 readiness | F-07 组件级回归覆盖 append / `Settle` 失败；G-02 用损坏审计注入写链失败，`RunServer` 在 open 失败时返回且未 `Serve` | 通过 |

**判定**：阶段 1 九条出口条件均通过，证据可复跑；状态 `draft`，待 owner 签署后转 `signed`。

## 二、门禁状态

| 门禁 | 状态 | 覆盖 | 结论 |
| --- | --- | --- | --- |
| G-00 `docs` | active | 引用可解析、术语禁词、编号登记、表格列数、版本头、无临时材料引用 | 跑绿 |
| G-01 `contract` | active | 未登记文件逐字一致、F 清单 + patch 前向重放、向量零 diff、七面 `face_digest` A/B 一致、差异清单三项 | 跑绿（full） |
| G-02 `slice` | active | 真实 echo 回合、TLS 仅加密、审计落盘、启动顺序 F-01、形态装配、CLI 二进制 echo、Client 无监听运行期断言、写链失败不监听 | 跑绿 |

CI（`.github/workflows/gates.yml`）在每次 push 跑 G-00、G-01 离线模式（`-mode=ci`：无上游挂载，只跑与上游无关的判据并打印 SKIP）与 `go test` / `go build`。逐字比对与 patch 重放需要 `build/gate-mount.json` 指向的 `hornet-base` 挂载，只在开发机 full 模式执行。

## 三、复跑命令

```bash
go run ./tools/gate/g00_docs
go run ./tools/gate/g01_contract          # 需要 hornet-base 挂载
go run ./tools/gate/g01_contract -mode=ci # 无挂载时
go run ./tools/gate/g02_slice
go test ./internal/... ./cmd/... ./patches/...
go build ./...
```

## 四、遗留与边界

1. F-04（持久 outbox、队列驱动回合循环、`run_id` / 序号持久化、有界退避）属阶段 2，本阶段不做；Client 目前一问一答，断线不排队。
2. Windows 目录 fsync 不可用，按 A-05 降级为「文件 `Sync` + rename + 尽力目录 fsync」，代价写在 `internal/basecopy/l2/hubsvc/ledger.go` 的 `syncDirBestEffort` 注释里。
3. TLS 只做加密：服务器身份仍由 bundle 的 `hub_fp` / `hub_pub` 与握手签名固定；自签证书仅在门禁内使用。
4. 闭包样本为上游 `hornet-base@cdba73d` 的逐字复制，来源与边界见 `dist/README.md`；它不是契约证据，契约一致性只由 G-01 判。

## 五、已补项（2026-12-01）

1. **F-01 listener 顺序**：`app.RunServer` 改为先打开审计 / 索引 / 账本，再 `hubsvc.Start`；G-02 用损坏 `audit.ndjson` 注入写链失败，断言无监听。
2. **Client 无监听运行期证据**：G-02 用 dummy server 把 Client 留在握手等待态，`listeningTCP(pid)` 采样 800ms，断言无 `LISTEN`。
3. **CLI 级二进制断言**：G-02 构建 `cmd/hornetharness`，用同一二进制完成 CLI Server / Client 的 `echo:cli echo`。
4. **Sync 故障端到端注入**：G-02 注入损坏审计，`RunServer` 返回错误且目标地址不可连接。

## 六、变更记录

| 版本 | 日期 | 变更 |
| --- | --- | --- |
| V1.3 | 2026-12-01 | owner 签署：状态 draft → accepted，阶段 1 关闭，阶段 2 开工 |
| V1.2 | 2026-12-01 | 补全四项待办：F-01 顺序、Client 无监听、CLI 二进制、Sync 注入；九条改判通过 |
| V1.1 | 2026-12-01 | 复核修正：4 条由「通过」改为「部分通过」，新增待补项；阶段 1 判定为未全部完成 |
| V1.0 | 2026-12-01 | 首版：九条出口条件证据、三门禁状态、复跑命令、遗留边界 |
