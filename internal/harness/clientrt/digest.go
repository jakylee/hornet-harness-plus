package clientrt

import (
	"crypto/sha256"
	"encoding/hex"
)

// digestText 是与 Server 侧 `text_digest` 同形的摘要（`sha256:<hex>`）。
// 只用于对账与去重，不承担保密职责：正文本身就在同目录的 `bodies/` 里。
func digestText(text string) string {
	sum := sha256.Sum256([]byte(text))
	return "sha256:" + hex.EncodeToString(sum[:])
}
