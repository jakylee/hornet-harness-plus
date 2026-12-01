// rekey.go 是 §14.1.1「rekey 帧」的线上形状：`rekey/req` 与 `rekey/resp`。
//
// 为什么这两条消息名此前不存在却不算"新增契约"：§14.1.1 的 `rekey` 小节早已把
// 两条帧的字段集写死在定义处（`rekey/req { kid_next, nonce, eph_pub_c, last_seq, sig }`、
// `rekey/resp { kid_next, nonce, eph_pub_s, sig, accept }`），§14 的 `kind` 枚举也
// 声明 `kind=1`（control）包含 rekey。缺的是实现，不是定义。本文件把定义照抄成代码，
// **不改任何字节口径**：字段名、字段集、编码位置一律以 §14.1.1 为准。
//
// 编码沿用握手期的既有惯例（不新造）：
//   - `eph_pub_*` 与 `sig` 在 JCS 里是 base64（与 `hello.eph_pub_c`、`auth.sig` 同源）；
//   - `nonce` 是 base64 字符串（与 `hello.nonce_c` 同源）；
//   - `kid_next` / `last_seq` 是整数，解包时按 `json.Number` 原文取（信封 `UseNumber`），
//     不经过 float64——2^53 以上会失真，而 `last_seq` 正是 32 位序号的上界附近。
package wire

import (
	"encoding/json"
	"fmt"
)

// rekey 帧的消息名（§14.1.1）。闭集追加两条，依据是定义处既有文本。
const (
	// TypeRekeyReq 由 Node 发起：带本端新 ephemeral 公钥与新代次。
	TypeRekeyReq = "rekey/req"
	// TypeRekeyResp 由 Hub 回应：带 Hub 侧新 ephemeral 公钥与是否接受。
	TypeRekeyResp = "rekey/resp"
)

// rekey 帧的字段名（定义处唯一，别处只引用）。
const (
	FieldKIDNext  = "kid_next"
	FieldEphPubC  = "eph_pub_c"
	FieldEphPubS  = "eph_pub_s"
	FieldLastSeq  = "last_seq"
	FieldAccept   = "accept"
	FieldRekeySig = "sig"
)

// RekeyFrame 是 `rekey/req` 与 `rekey/resp` 的共同解析结果。
//
// 两条帧共用结构而不是各写一套：它们的差异只在"哪一侧的 ephemeral"与"要不要 accept"，
// 拆开会让"kid_next 校验"出现两份口径。
type RekeyFrame struct {
	// KIDNext 是请求切换到的代次，必须严格等于当前代 +1（§14.1.1）。
	KIDNext uint32
	// Nonce 是本帧的防重放随机串（不参与 kid 派生，只进签名）。
	Nonce string
	// EphPub 是发起方/响应方的**一次性** X25519 公钥（每次 rekey 重新生成）。
	EphPub []byte
	// LastSeq 是发起方切换前发出的最后一帧序号；响应方据此判断在途帧范围。
	// `rekey/resp` 不带此字段，其值为 0。
	LastSeq uint32
	// Sig 是发起方/响应方的 Ed25519 签名，覆盖 `kid_next‖nonce‖eph_pub[‖last_seq]`。
	Sig []byte
	// Accept 只对 `rekey/resp` 有意义：Hub 是否接受本次切换。
	Accept bool
}

// RekeyReqBody 组 `rekey/req`（§14.1.1）。
func RekeyReqBody(kidNext uint32, nonce string, ephPubC, sig []byte, lastSeq uint32) map[string]any {
	return map[string]any{
		FieldKIDNext:  kidNext,
		"nonce":       nonce,
		FieldEphPubC:  ephPubC,
		FieldLastSeq:  lastSeq,
		FieldRekeySig: sig,
	}
}

// RekeyRespBody 组 `rekey/resp`（§14.1.1）。
func RekeyRespBody(kidNext uint32, nonce string, ephPubS, sig []byte, accept bool) map[string]any {
	return map[string]any{
		FieldKIDNext:  kidNext,
		"nonce":       nonce,
		FieldEphPubS:  ephPubS,
		FieldRekeySig: sig,
		FieldAccept:   accept,
	}
}

// ParseRekeyReq 严格解析 `rekey/req`。
//
// 严格的口径与 `ParseCompletion` 一致：字段集恰好五个、未知字段拒、缺必填拒。
// 拼错的键若被静默忽略，后果是"kid_next 读成 0"——那是把代次回退成 0，
// 而不是一条能看出问题的错误。
func ParseRekeyReq(body map[string]any) (RekeyFrame, error) {
	want := []string{FieldKIDNext, "nonce", FieldEphPubC, FieldLastSeq, FieldRekeySig}
	if err := requireExactKeys(body, want, "rekey/req"); err != nil {
		return RekeyFrame{}, err
	}
	kid, err := uint32Field(body, FieldKIDNext)
	if err != nil {
		return RekeyFrame{}, err
	}
	last, err := uint32Field(body, FieldLastSeq)
	if err != nil {
		return RekeyFrame{}, err
	}
	eph, err := bytesField(body, FieldEphPubC, 32)
	if err != nil {
		return RekeyFrame{}, err
	}
	sig, err := bytesField(body, FieldRekeySig, 64)
	if err != nil {
		return RekeyFrame{}, err
	}
	nonce, _ := body["nonce"].(string)
	if nonce == "" {
		return RekeyFrame{}, fmt.Errorf("wire: rekey/req 缺 nonce")
	}
	return RekeyFrame{KIDNext: kid, Nonce: nonce, EphPub: eph, LastSeq: last, Sig: sig}, nil
}

// ParseRekeyResp 严格解析 `rekey/resp`。
func ParseRekeyResp(body map[string]any) (RekeyFrame, error) {
	want := []string{FieldKIDNext, "nonce", FieldEphPubS, FieldRekeySig, FieldAccept}
	if err := requireExactKeys(body, want, "rekey/resp"); err != nil {
		return RekeyFrame{}, err
	}
	kid, err := uint32Field(body, FieldKIDNext)
	if err != nil {
		return RekeyFrame{}, err
	}
	eph, err := bytesField(body, FieldEphPubS, 32)
	if err != nil {
		return RekeyFrame{}, err
	}
	sig, err := bytesField(body, FieldRekeySig, 64)
	if err != nil {
		return RekeyFrame{}, err
	}
	nonce, _ := body["nonce"].(string)
	if nonce == "" {
		return RekeyFrame{}, fmt.Errorf("wire: rekey/resp 缺 nonce")
	}
	accept, ok := body[FieldAccept].(bool)
	if !ok {
		return RekeyFrame{}, fmt.Errorf("wire: rekey/resp 的 accept 必须是布尔")
	}
	return RekeyFrame{KIDNext: kid, Nonce: nonce, EphPub: eph, Sig: sig, Accept: accept}, nil
}

// requireExactKeys 要求 body 的键集与 want 完全一致。
func requireExactKeys(body map[string]any, want []string, what string) error {
	if len(body) != len(want) {
		return fmt.Errorf("wire: %s 字段数 %d，应为 %d", what, len(body), len(want))
	}
	for _, k := range want {
		if _, ok := body[k]; !ok {
			return fmt.Errorf("wire: %s 缺字段 %s", what, k)
		}
	}
	return nil
}

// uint32Field 从一个整数字段取 uint32；负数、小数、超上界一律拒。
//
// 同时接受原生整数与 `json.Number`：同一份 body 有两种形态——内存里刚构造出来时
// 字段是 Go 的 `uint32`，从线上下来的则是 `json.Number`（信封 `UseNumber`）。
// 只认一种会让"自己组的帧自己解析不过"这种荒谬的失败出现在单测里而不是线上。
func uint32Field(body map[string]any, key string) (uint32, error) {
	switch v := body[key].(type) {
	case uint32:
		return v, nil
	case uint:
		if v > 0xFFFFFFFF {
			return 0, fmt.Errorf("wire: %s 超出 uint32 范围: %d", key, v)
		}
		return uint32(v), nil
	case int:
		if v < 0 || int64(v) > 0xFFFFFFFF {
			return 0, fmt.Errorf("wire: %s 超出 uint32 范围: %d", key, v)
		}
		return uint32(v), nil
	case int64:
		if v < 0 || v > 0xFFFFFFFF {
			return 0, fmt.Errorf("wire: %s 超出 uint32 范围: %d", key, v)
		}
		return uint32(v), nil
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("wire: %s 不是整数: %v", key, err)
		}
		if n < 0 || n > 0xFFFFFFFF {
			return 0, fmt.Errorf("wire: %s 超出 uint32 范围: %d", key, n)
		}
		return uint32(n), nil
	case float64:
		// 只接受"看起来是整数"的值；用 float64 承载 2^31 附近的 seq 本身不安全，
		// 但这里拒掉非整数值即可，真正的失真防线在信封的 UseNumber。
		if v < 0 || v > 0xFFFFFFFF || v != float64(uint64(v)) {
			return 0, fmt.Errorf("wire: %s 不是合法 uint32: %v", key, v)
		}
		return uint32(v), nil
	default:
		return 0, fmt.Errorf("wire: %s 类型应为整数", key)
	}
}

// bytesField 取一个定长字节字段（[]byte 或 base64 字符串）。
//
// 复用 `NormalizeSignatures`：线上字符串→内存 []byte 的转换必须只有一处（与握手期
// 同一口径），否则同一份消息"发出去"与"验回来"会有两种形态。
func bytesField(body map[string]any, key string, want int) ([]byte, error) {
	m := map[string]any{key: body[key]}
	if err := NormalizeSignatures(m, key); err != nil {
		return nil, err
	}
	b, _ := m[key].([]byte)
	if len(b) != want {
		return nil, fmt.Errorf("wire: %s 长度 %d，应为 %d", key, len(b), want)
	}
	return b, nil
}
