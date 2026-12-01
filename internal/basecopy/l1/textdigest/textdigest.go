// Package textdigest 是"正文摘要"的唯一实现：`sha256:` + 小写 hex。
//
// 口径依据：《权威方案》§13.1（两层事实源）——链上只留摘要，原文留在会话内存。
// 单独成包的原因：骨架（`hubsvc`）与认知实现（`internal/l3/cognition`）都要算它，
// 两边各写一遍就是一个口径两份实现（`AGENTS.md` §3）。本包无依赖，只此一个函数。
package textdigest

import (
	"crypto/sha256"
	"encoding/hex"
)

// Prefix 是摘要的固定前缀，`sha256:` 逐字不得改动（链上字段的既有形态）。
const Prefix = "sha256:"

// Of 返回正文的摘要；空串也有确定摘要（不是特例，避免调用方各自分支）。
func Of(s string) string {
	sum := sha256.Sum256([]byte(s))
	return Prefix + hex.EncodeToString(sum[:])
}
