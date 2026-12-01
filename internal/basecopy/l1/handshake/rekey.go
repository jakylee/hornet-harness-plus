// rekey.go 是 §14.1.1「`rekey` 帧两端均须签名」的签名口径实现。
//
// 依据与边界：
//   - 定义处 §14.1.1 只写了"`sig` 覆盖 `kid_next‖nonce‖eph_pub‖last_seq`，防中间人替换
//     ephemeral"，**没有给签名标签**。本文件按握手四个标签的同构命名取 `hbs-rekey`，
//     并登记为本地实现口径（`open-questions.md` Q-P19-1，未进定义处）；
//   - 拼接方式沿用 §6.3 的既有语义：`SHA256(JCS(parts))` 字节后直接拼标签 UTF-8，
//     与 `hbs-challenge`/`hbs-auth`/`hbs-welcome` 完全同构，不新造序列化；
//   - `rekey/req` 与 `rekey/resp` 的 `parts` 长度不同（4 项 vs 3 项），因此同一标签下
//     两者不可能互相冒用——JCS 数组长度变即摘要变。
package handshake

import (
	"crypto/ed25519"
	"fmt"
)

// LabelRekey 是 rekey 帧的签名标签（本地实现口径，见 Q-P19-1）。
const LabelRekey = "hbs-rekey"

// RekeyParts 组 `rekey/req` 的签名输入：`kid_next ‖ nonce ‖ eph_pub_c ‖ last_seq`。
func RekeyParts(kidNext uint32, nonce string, ephPub []byte, lastSeq uint32) []any {
	return []any{kidNext, nonce, ephPub, lastSeq}
}

// RekeyRespParts 组 `rekey/resp` 的签名输入：`kid_next ‖ nonce ‖ eph_pub_s`。
//
// 不带 `last_seq` 是定义处的字面（resp 没有该字段）；不额外拼 `accept`——`accept=false`
// 时响应方不会带新 ephemeral，签名也就没有可保护的对象，此时按"不接受"直接断开。
func RekeyRespParts(kidNext uint32, nonce string, ephPub []byte) []any {
	return []any{kidNext, nonce, ephPub}
}

// SignRekey 用发起方私钥签 `rekey/req`。
func SignRekey(priv ed25519.PrivateKey, kidNext uint32, nonce string, ephPub []byte, lastSeq uint32) ([]byte, error) {
	return Sign(priv, RekeyParts(kidNext, nonce, ephPub, lastSeq), LabelRekey)
}

// VerifyRekey 验 `rekey/req` 的签名。
func VerifyRekey(pub ed25519.PublicKey, kidNext uint32, nonce string, ephPub []byte, lastSeq uint32, sig []byte) error {
	return Verify(pub, RekeyParts(kidNext, nonce, ephPub, lastSeq), LabelRekey, sig)
}

// SignRekeyResp 用响应方私钥签 `rekey/resp`。
func SignRekeyResp(priv ed25519.PrivateKey, kidNext uint32, nonce string, ephPub []byte) ([]byte, error) {
	return Sign(priv, RekeyRespParts(kidNext, nonce, ephPub), LabelRekey)
}

// VerifyRekeyResp 验 `rekey/resp` 的签名。
func VerifyRekeyResp(pub ed25519.PublicKey, kidNext uint32, nonce string, ephPub []byte, sig []byte) error {
	return Verify(pub, RekeyRespParts(kidNext, nonce, ephPub), LabelRekey, sig)
}

// RekeyTag 只是把标签拼进错误消息，便于日志里一眼看出是哪类签名失败。
func RekeyTag() string { return LabelRekey }

// ensureLabelAccepted 让 `checkLabel` 的白名单与本节保持一致（编译期守护）：
// 若有人把 `LabelRekey` 从白名单里删了，这里会立刻失败而不是等到运行期。
func init() {
	if err := checkLabel(LabelRekey); err != nil {
		panic(fmt.Sprintf("handshake: rekey 标签未进白名单：%v", err))
	}
}
