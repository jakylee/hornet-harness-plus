// resume.go 是 §6.5「续连」的签名口径实现。
//
// 依据与边界：
//   - §6.5 的请求体里有 `sig`，但**没写覆盖范围、没给标签**——`internal/l1/resume`
//     的包注释自己就标着 `<待确认>`，并把校验抽象成调用方注入的 `VerifySig`。
//     本轮由 owner 拍板（`decisions.md#D-170`，四项建议全采纳），把覆盖范围定为
//     "§6.5 的六个判定字段 + `proto` + `nonce`"，标签取 `hbs-resume`（与
//     `hbs-challenge`/`hbs-auth`/`hbs-welcome`/`hbs-intent`/`hbs-rekey` 同构命名）。
//   - **`nonce` 与 `proto` 必须进签名**：§14.1 要求握手前明文帧带这两个字段防重放，
//     若它们不在签名材料里，攻击者可以拿一条旧签名配一个新 nonce 重放——防重放的
//     字段自己不受保护，等于没有。
//   - 拼接方式沿用 §6.3 的既有语义：`SHA256(JCS(parts))` 字节后直接拼标签 UTF-8，
//     不新造序列化。
//   - `resume` 的 parts 是 11 项（`hbs/8` 起把链头三项签入）、`resume/ok` 是 3 项：JCS 数组长度变即摘要变，
//     同一标签下两者不可能互相冒用（与 `rekey/req` 4 项 vs `rekey/resp` 3 项同理）。
package handshake

import (
	"crypto/ed25519"
	"fmt"
)

// LabelResume 是续连帧的签名标签（本轮实现口径，见 Q-P19-2 与 D-170）。
const LabelResume = "hbs-resume"

// ResumeParts 组 `resume` 的签名输入（`hbs/8` 起 11 项）：
// `proto ‖ nonce ‖ session_id ‖ epoch ‖ last_seq ‖ seen_seq ‖ seen_hash ‖ seen_state ‖
//  contract_root ‖ composition_root ‖ scene_digest`。
//
// 为什么把链头三项也签进去（Q-P19-6）：它们是续连判据的**输入**，不签就能被中间人改成
// "与我这条链一致"从而骗过缺口判定——判据的输入不受保护，判据等于形同虚设。
//
// 顺序与 `wire.ResumeBody` 的字段序一致，便于两侧对齐；`sig` 自身不进材料。
func ResumeParts(proto, nonce, sessionID string, epoch uint64, lastSeq, seenSeq uint32,
	seenHash, seenState, contractRoot, compRoot, sceneDigest string) []any {
	return []any{proto, nonce, sessionID, epoch, lastSeq, seenSeq, seenHash, seenState,
		contractRoot, compRoot, sceneDigest}
}

// SignResume 用 Node 私钥签 `resume`。
func SignResume(priv ed25519.PrivateKey, proto, nonce, sessionID string, epoch uint64,
	lastSeq, seenSeq uint32, seenHash, seenState, contractRoot, compRoot, sceneDigest string) ([]byte, error) {
	return Sign(priv, ResumeParts(proto, nonce, sessionID, epoch, lastSeq, seenSeq,
		seenHash, seenState, contractRoot, compRoot, sceneDigest), LabelResume)
}

// VerifyResume 验 Node 的 `resume` 签名。
func VerifyResume(pub ed25519.PublicKey, proto, nonce, sessionID string, epoch uint64,
	lastSeq, seenSeq uint32, seenHash, seenState, contractRoot, compRoot, sceneDigest string, sig []byte) error {
	return Verify(pub, ResumeParts(proto, nonce, sessionID, epoch, lastSeq, seenSeq,
		seenHash, seenState, contractRoot, compRoot, sceneDigest), LabelResume, sig)
}

// ResumeOKParts 组 `resume/ok` 的签名输入：`session_id ‖ epoch ‖ seq`。
//
// 不带 `proto`/`nonce`：响应帧不需要自己的防重放串（它只在"刚发出 resume 的那条
// 连接上"有意义），而 `seq` 是 Node 唯一要采信的数值，必须被签。
func ResumeOKParts(sessionID string, epoch uint64, seq uint32) []any {
	return []any{sessionID, epoch, seq}
}

// SignResumeOK 用 Hub 私钥签 `resume/ok`。
func SignResumeOK(priv ed25519.PrivateKey, sessionID string, epoch uint64, seq uint32) ([]byte, error) {
	return Sign(priv, ResumeOKParts(sessionID, epoch, seq), LabelResume)
}

// VerifyResumeOK 验 Hub 的 `resume/ok` 签名。
func VerifyResumeOK(pub ed25519.PublicKey, sessionID string, epoch uint64, seq uint32, sig []byte) error {
	return Verify(pub, ResumeOKParts(sessionID, epoch, seq), LabelResume, sig)
}

// ensureLabelAccepted 让 `checkLabel` 的白名单与本节保持一致（编译期守护）：
// 若有人把 `LabelResume` 从白名单里删了，这里会立刻 panic 而不是等到运行期才断链。
func init() {
	if err := checkLabel(LabelResume); err != nil {
		panic(fmt.Sprintf("handshake: resume 标签未进白名单：%v", err))
	}
}
