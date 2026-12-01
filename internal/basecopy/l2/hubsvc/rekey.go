package hubsvc

// rekey.go 是 Hub 侧 §14.1.1 `rekey` 的响应端。
//
// 分工（定义处 §14.1.1）：**只有 Node 发起 `rekey/req`**（字段 `eph_pub_c` 是客户端
// ephemeral），Hub 回 `rekey/resp`。所以 Hub 侧没有"主动 rekey"的入口——这不是
// 少写了一半，是契约只给了单向。
//
// 失败即断链：§14.1.1「失败：不降级、不沿用旧密钥，按 §8.4 断开并走全握手」。
// 所以本文件的每个错误路径都返回 false 让读协程收尾，而不是"忽略这一帧继续跑"。
// 一次失败的 rekey 若被忽略，两端会各自停在不同 kid 上，症状是"之后每帧都认证失败"，
// 比直接断开难查得多。

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/ecdh"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/handshake"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/rekey"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/framecodec"
)

// rekey 的错误码。
//
// `CodeRekeyInvalid` 是定义处 §14.1.1 的原字面（"跳号即 `PROTO_REKEY_INVALID` 并断链"）。
// 另两个取 §14.3 的前缀（`AUTH_` / `INTERNAL`），具体字面量未在定义处枚举——
// 它们是"断链理由"的通信载体，不进向量，也不改变任何判定。
const (
	CodeRekeyInvalid = "PROTO_REKEY_INVALID"
	CodeRekeyAuth    = "AUTH_FAILED"
	CodeRekeyInner   = "INTERNAL_ERROR"
)

// pickSealer 是读帧路径的代次选择器（`wire.ReadSealedKID` 的回调）。
//
// 两代窗口由 `rekey.Manager` 判定（当前代 + 上一代）；超出即协议违例，不尝试用
// 当前代硬解——硬解必然失败，而失败信息会指向"认证失败"而不是"kid 不认识"。
func (l *turnLoop) pickSealer(kid uint32) (framecodec.Sealer, error) {
	if l.rk == nil {
		if kid != 0 {
			return nil, fmt.Errorf("%w：本连接未启用 rekey，收到 kid=%d", wire.ErrKidUnexpected, kid)
		}
		return l.sealer, nil
	}
	s, err := l.rk.SealerFor(kid)
	if err != nil {
		return nil, fmt.Errorf("%w：%v", wire.ErrKidUnexpected, err)
	}
	return s, nil
}

// handleRekeyReq 结算一条 `rekey/req`：验签 → 派生新代 → 回 resp → 切代。
//
// 返回 false 表示连接必须收尾（读协程会 `finishRead`），与 §14.1.1 的"失败即断链"一致。
func (l *turnLoop) handleRekeyReq(body map[string]any) bool {
	f, err := wire.ParseRekeyReq(body)
	if err != nil {
		l.reject(CodeBadIntent, "rekey/req 形状不合法："+err.Error())
		return false
	}
	// 顺序：先验签再判代次。反过来会让"伪造帧"以 `PROTO_REKEY_INVALID` 被点名，
	// 而它真正的问题是签名——错误信息会把排查方向带偏。
	if err := handshake.VerifyRekey(l.sess.NodePub(), f.KIDNext, f.Nonce, f.EphPub, f.LastSeq, f.Sig); err != nil {
		l.reject(CodeRekeyAuth, "rekey/req 验签失败")
		return false
	}
	cur, ok := l.rk.KID()
	if !ok {
		l.reject(CodeBadIntent, "rekey/req 早于密钥初始化")
		return false
	}
	if f.KIDNext != cur+1 {
		// §14.1.1：跳号即 `PROTO_REKEY_INVALID` 并断链（不试图"追到"请求的代次）。
		l.reject(CodeRekeyInvalid, fmt.Sprintf("rekey 代次必须严格 +1：当前 kid=%d，请求 %d", cur, f.KIDNext))
		return false
	}
	if len(f.EphPub) != 32 {
		l.reject(CodeBadIntent, "rekey/req 的 eph_pub_c 长度不符")
		return false
	}

	// 每次 rekey 用**一次性** ephemeral（§14.1.1「每次握手/每次 rekey 一次性 ephemeral」）：
	// 不复用握手期的共享密钥，否则 kid 递增只是换了标签、没有换秘密，前向保密不成立。
	pair, err := ecdh.Generate()
	if err != nil {
		l.reject(CodeRekeyInner, "rekey 生成 ephemeral 失败")
		return false
	}
	shared, err := pair.Shared(f.EphPub)
	if err != nil {
		l.reject(CodeBadIntent, "rekey 计算共享密钥失败")
		return false
	}
	keys, err := l.rk.Rekey(shared, f.KIDNext)
	if err != nil {
		l.reject(CodeBadIntent, "rekey 派生新代失败："+err.Error())
		return false
	}

	nonce, err := rekeyNonce()
	if err != nil {
		l.reject(CodeRekeyInner, "rekey 生成 nonce 失败")
		return false
	}
	sig, err := handshake.SignRekeyResp(l.a.priv, f.KIDNext, nonce, pair.Public())
	if err != nil {
		l.reject(CodeRekeyInner, "rekey/resp 签名失败")
		return false
	}
	resp := wire.RekeyRespBody(f.KIDNext, nonce, pair.Public(), sig, true)

	// 发 resp 与切代必须在同一把写锁内：
	// 心跳协程可能并发发 ping，若"resp 已发、sealer 未换"，下一帧会用旧 kid 封而
	// 对端已准备切——TCP 有序保证对端先处理 resp 再处理 ping，但前提是**切代发生在
	// resp 之后、且之后不再有旧 kid 的帧**。锁内完成才能同时满足这两条。
	l.writeMu.Lock()
	l.seq++
	raw, err := wire.EncodeSealed(wire.KindControl, l.seq, wire.ChanControl,
		wire.TypeRekeyResp, resp, l.tag, l.sealer)
	if err == nil {
		// C4（D-189）：控制帧插队；**必须等它真写完**再切 sealer——否则下一帧
		// 用新 kid 封的帧可能先落到 tcp 上，对端按旧 kid 解不开。
		err = l.writer().submit(raw, l.writeBudgetFor(), true)
	}
	if err == nil {
		l.sealer = rekey.Wrap(keys)
	}
	l.writeMu.Unlock()
	if err != nil {
		l.reject(CodeRekeyInner, "rekey/resp 写失败")
		return false
	}

	// 只进运行日志，不进审计链：链上落一条需要新增事件名（`session/rekey`），
	// 属扩事件闭集，待裁决；在此之前"rekey 发生过"由运行日志回答。
	l.a.note(l.sess, "rekey", map[string]any{
		"kid_from": cur, "kid_to": f.KIDNext, "last_seq": f.LastSeq,
	})
	return true
}

// rekeyNonce 生成本帧的防重放随机串（base64url，与 `hello.nonce_c` 同形态）。
func rekeyNonce() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
