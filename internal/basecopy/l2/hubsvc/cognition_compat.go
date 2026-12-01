package hubsvc

// cognition_compat.go 是 P18.2-b 的收口面：认知实现已切到 `internal/l3/cognition`，
// 骨架只保留三样东西——端口类型、口径常量别名、摘要函数转发。骨架不再 import 任何
// `memory*`/`reflect*`/`claim*` 实现包（`tools/checkpurity` 盯这一条）。
//
// 为什么保留别名而不是全库改名：调换期会同时出现"骨架旧名"与"实现新名"，
// 别名让 diff 只落在接线点；别名本身没有语义，改名的收益低于一次全量改名的风险。

import (
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/ports"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/textdigest"
)

// 认知端口的输入/输出形状：定义处 `internal/l1/ports`。
type (
	// TraceEvent 是一次回合内面向对账的最小事件视图。
	TraceEvent = ports.TraceEvent
	// SettleResult 是一次回合尾对账的结论。
	SettleResult = ports.SettleResult
)

// 认知口径常量：定义处 `internal/l1/ports`（骨架与实现共用，不得各存一份）。
const (
	TraceToolResult         = ports.TraceToolResult
	TraceMemoryRecall       = ports.TraceMemoryRecall
	CognitionSpanPrefix     = ports.CognitionSpanPrefix
	MemoryScopeDeniedDetail = ports.MemoryScopeDeniedDetail
	CodeMemoryScopeDenied   = ports.CodeMemoryScopeDenied
)

// ErrAuditWrite 标记"认知事件没写进链"（I6 fail-closed 的判据）；定义处 `internal/l1/ports`。
var ErrAuditWrite = ports.ErrAuditWrite

// digestOfText 是正文摘要：`sha256:` + hex。链上只留它，原文留在会话内存。
//
// 实现在 `internal/l1/textdigest`（认知实现与骨架共用同一份，避免两处算同一口径）。
func digestOfText(s string) string { return textdigest.Of(s) }
