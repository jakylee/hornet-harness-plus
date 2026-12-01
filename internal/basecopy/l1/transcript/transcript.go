// Package transcript 实现握手 transcript 口径（《权威方案》§6.2、§7.6）。
//
// 口径：`transcript_hash = SHA256(JCS(hello‖challenge_full‖auth_full‖welcome_full))`，
// 其中 `A‖B‖C‖D` 表示按序组成 JSON 数组后做 JCS（RFC 8785）；签名输入只含 `*_unsigned`
// 字段，不含 `hub_sig`/`sig` 本身。
//
// JCS 由 `internal/protocol/jcs` 提供（P1.2 前置，见 `decisions.md#D-014`）。
package transcript

import (
	"encoding/hex"
	"fmt"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// Names 是四步的固定顺序，顺序本身进入 digest，不得重排。
var Names = [4]string{"hello", "challenge", "auth", "welcome"}

// Digest 计算 transcript_hash：四段按 Names 顺序组成数组后做 JCS 再 SHA-256。
func Digest(hello, challenge, auth, welcome any) ([32]byte, error) {
	return jcs.Hash([]any{hello, challenge, auth, welcome})
}

// Hex 是 digest 的小写十六进制表示，仅用于日志与比对输出，不是契约表示。
func Hex(d [32]byte) string {
	return hex.EncodeToString(d[:])
}

// Equal 比对两端 digest。
func Equal(a, b [32]byte) bool {
	return a == b
}

// StripSig 深拷贝对象并删除键名以 `_sig` 结尾的字段，用于构造签名输入。
//
// 说明：最终字段集以 P2.2 的 `handshake` 固定向量为准；本函数只保证"签名附本身不进签名输入"，
// 不承担字段命名裁决。
func StripSig(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if isSigKey(k) {
				continue
			}
			out[k] = StripSig(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = StripSig(val)
		}
		return out
	default:
		return v
	}
}

func isSigKey(k string) bool {
	// 握手字段中签名字段有两种形态：`hub_sig`（challenge）与裸 `sig`（auth/welcome）。
	if k == "sig" {
		return true
	}
	const suffix = "_sig"
	if len(k) < len(suffix) {
		return false
	}
	return k[len(k)-len(suffix):] == suffix
}

// Check covers 一条断言：签名输入中不得出现 `*_sig` 字段（失败即返回错误）。
func CheckSignatureInput(v any) error {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if isSigKey(k) {
				return fmt.Errorf("transcript: 签名输入含签名字段 %q", k)
			}
			if err := CheckSignatureInput(val); err != nil {
				return err
			}
		}
	case []any:
		for _, val := range x {
			if err := CheckSignatureInput(val); err != nil {
				return err
			}
		}
	}
	return nil
}
