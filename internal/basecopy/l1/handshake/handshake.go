// Package handshake 实现握手四步的签名与 transcript 口径（《权威方案》§6.2–§6.4）。
//
// 三处签名口径逐字取自 §6.3：
//   - `challenge.hub_sig = Ed25519(hub_priv, SHA256(JCS(hello‖challenge_unsigned)) + "hbs-challenge")`
//   - `auth.sig        = Ed25519(node_priv, SHA256(JCS(hello‖challenge_full‖auth_unsigned)) + "hbs-auth")`
//   - `welcome.sig     = Ed25519(hub_priv, SHA256(JCS(hello‖challenge_full‖auth_full‖welcome_unsigned)) + "hbs-welcome")`
//   - `transcript_hash = SHA256(JCS(hello‖challenge_full‖auth_full‖welcome_full))`
//
// 消息在运行期以 `map[string]any` 表示，避免 Go 结构体字段增删导致"hello 全文"被悄然裁剪。
// 签名输入一律 `*_unsigned`，即去掉 `hub_sig` / `sig` 本身。
package handshake

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"fmt"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/transcript"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// 签名域标签（§6.3）。
const (
	LabelChallenge = "hbs-challenge"
	LabelAuth      = "hbs-auth"
	LabelWelcome   = "hbs-welcome"
)

var (
	// ErrBadSignature 表示签名验证失败。
	ErrBadSignature = errors.New("handshake: 签名验证失败")
	// ErrMissingSig 表示消息缺少应有的签名字段。
	ErrMissingSig = errors.New("handshake: 消息缺少签名字段")
	// ErrDowngrade 表示 Hub 选择了 Node 未提议的值。
	ErrDowngrade = errors.New("handshake: 选择值超出 Node 提议集合")
	// ErrCompositionMismatch 表示两端 `composition_root` 不一致。
	ErrCompositionMismatch = errors.New("handshake: composition_root 不一致")
)

// SignMessage 计算签名消息：`SHA256(JCS(parts))` 字节后直接拼接标签 UTF-8 字节（§6.3 的 `+` 语义）。
func SignMessage(parts []any, label string) ([]byte, error) {
	d, err := jcs.Hash(parts)
	if err != nil {
		return nil, err
	}
	msg := make([]byte, 0, len(d)+len(label))
	msg = append(msg, d[:]...)
	msg = append(msg, []byte(label)...)
	return msg, nil
}

// Sign 对 parts 做签名；标签必须在白名单内（四个握手标签 + `hbs-rekey`）。
func Sign(priv ed25519.PrivateKey, parts []any, label string) ([]byte, error) {
	if err := checkLabel(label); err != nil {
		return nil, err
	}
	msg, err := SignMessage(parts, label)
	if err != nil {
		return nil, err
	}
	return ed25519.Sign(priv, msg), nil
}

// Verify 验证签名；失败返回 `ErrBadSignature`。
func Verify(pub ed25519.PublicKey, parts []any, label string, sig []byte) error {
	if err := checkLabel(label); err != nil {
		return err
	}
	msg, err := SignMessage(parts, label)
	if err != nil {
		return err
	}
	if !ed25519.Verify(pub, msg, sig) {
		return ErrBadSignature
	}
	return nil
}

func checkLabel(label string) error {
	switch label {
	case LabelChallenge, LabelAuth, LabelWelcome, LabelRekey, LabelResume:
		return nil
	}
	return fmt.Errorf("handshake: 未知签名标签 %q", label)
}

// TranscriptHash 由四段全文求 transcript_hash（§6.3）。
func TranscriptHash(hello, challengeFull, authFull, welcomeFull any) ([32]byte, error) {
	return transcript.Digest(hello, challengeFull, authFull, welcomeFull)
}

// ChallengeUnsigned 返回 challenge 去掉 `hub_sig` 的副本；缺 `hub_sig` 视为非法消息。
func ChallengeUnsigned(full map[string]any) (map[string]any, error) {
	if _, ok := full["hub_sig"]; !ok {
		return nil, fmt.Errorf("%w: challenge 缺 hub_sig", ErrMissingSig)
	}
	return stripKeys(full, "hub_sig"), nil
}

// AuthUnsigned 返回 auth 去掉 `sig` 的副本；缺 `sig` 视为非法消息。
func AuthUnsigned(full map[string]any) (map[string]any, error) {
	if _, ok := full["sig"]; !ok {
		return nil, fmt.Errorf("%w: auth 缺 sig", ErrMissingSig)
	}
	return stripKeys(full, "sig"), nil
}

// WelcomeUnsigned 返回 welcome 去掉 `sig` 的副本。
func WelcomeUnsigned(full map[string]any) (map[string]any, error) {
	if _, ok := full["sig"]; !ok {
		return nil, fmt.Errorf("%w: welcome 缺 sig", ErrMissingSig)
	}
	return stripKeys(full, "sig"), nil
}

// SignChallenge 生成 `hub_sig`：输入 hello 与 challenge_unsigned（不含 hub_sig）。
func SignChallenge(hubPriv ed25519.PrivateKey, hello, challengeUnsigned map[string]any) ([]byte, error) {
	return Sign(hubPriv, []any{hello, challengeUnsigned}, LabelChallenge)
}

// SignAuth 生成 `auth.sig`：输入 hello、challenge_full 与 auth_unsigned。
func SignAuth(nodePriv ed25519.PrivateKey, hello, challengeFull, authUnsigned map[string]any) ([]byte, error) {
	return Sign(nodePriv, []any{hello, challengeFull, authUnsigned}, LabelAuth)
}

// SignWelcome 生成 `welcome.sig`：输入 hello、challenge_full、auth_full 与 welcome_unsigned。
func SignWelcome(hubPriv ed25519.PrivateKey, hello, challengeFull, authFull, welcomeUnsigned map[string]any) ([]byte, error) {
	return Sign(hubPriv, []any{hello, challengeFull, authFull, welcomeUnsigned}, LabelWelcome)
}

// VerifyChallenge 用 hub_pub 验 `challenge.hub_sig`。
func VerifyChallenge(hubPub ed25519.PublicKey, hello, challengeFull map[string]any) error {
	sig, err := sigBytes(challengeFull, "hub_sig")
	if err != nil {
		return err
	}
	unsigned, err := ChallengeUnsigned(challengeFull)
	if err != nil {
		return err
	}
	return Verify(hubPub, []any{hello, unsigned}, LabelChallenge, sig)
}

// VerifyAuth 用 node_pub 验 `auth.sig`；只证设备，不承载用户身份（I-USER）。
func VerifyAuth(nodePub ed25519.PublicKey, hello, challengeFull, authFull map[string]any) error {
	sig, err := sigBytes(authFull, "sig")
	if err != nil {
		return err
	}
	unsigned, err := AuthUnsigned(authFull)
	if err != nil {
		return err
	}
	return Verify(nodePub, []any{hello, challengeFull, unsigned}, LabelAuth, sig)
}

// VerifyWelcome 用 hub_pub 验 `welcome.sig`。
func VerifyWelcome(hubPub ed25519.PublicKey, hello, challengeFull, authFull, welcomeFull map[string]any) error {
	sig, err := sigBytes(welcomeFull, "sig")
	if err != nil {
		return err
	}
	unsigned, err := WelcomeUnsigned(welcomeFull)
	if err != nil {
		return err
	}
	return Verify(hubPub, []any{hello, challengeFull, authFull, unsigned}, LabelWelcome, sig)
}

// SecurityProfileOf 取 `hello.security_profile`（§6.2）。
//
// 只做取值，不做判定：档位谱系与 floor 校验在 `internal/l1/secprofile`，
// 本包不引入该依赖（判定层零依赖，便于 A/B 两侧对同一向量各自判定）。
// 字段缺失或非字符串时返回空串，由判定层归入 `unknown_profile` 并拒连——
// 返回空串而不是报错，是因为"缺字段"与"写了不认识的值"在 §9.4 口径下同属
// "无法确认对端保护强度"，处理方式一致。
func SecurityProfileOf(hello map[string]any) string {
	s, _ := hello["security_profile"].(string)
	return s
}

// ValidateChosen 实现抗降级：`challenge.chosen` 中出现、且 hello 有同名提议的每一项，
// 其取值必须落在 hello 的提议集合内。hello 未提议的键不在此裁决（由后续阶段的口径表补齐）。
func ValidateChosen(hello, challengeFull map[string]any) error {
	proposal, ok := hello["proposal"].(map[string]any)
	if !ok {
		// hello 未携带结构化提议集合时只做 chosen 存在性检查，不臆造比较口径。
		if _, ok := challengeFull["chosen"]; !ok {
			return fmt.Errorf("handshake: challenge 缺 chosen")
		}
		return nil
	}
	chosen, ok := challengeFull["chosen"].(map[string]any)
	if !ok {
		return fmt.Errorf("handshake: challenge 缺 chosen")
	}
	for k, cv := range chosen {
		pv, ok := proposal[k]
		if !ok {
			continue
		}
		if err := within(pv, cv); err != nil {
			return fmt.Errorf("%w: 键 %q", ErrDowngrade, k)
		}
	}
	return nil
}

func within(proposed, chosen any) error {
	switch p := proposed.(type) {
	case []any:
		allowed := make(map[string]struct{}, len(p))
		for _, e := range p {
			if s, ok := e.(string); ok {
				allowed[s] = struct{}{}
			}
		}
		switch c := chosen.(type) {
		case string:
			if _, ok := allowed[c]; !ok {
				return ErrDowngrade
			}
		case []any:
			for _, e := range c {
				s, ok := e.(string)
				if !ok {
					return ErrDowngrade
				}
				if _, ok := allowed[s]; !ok {
					return ErrDowngrade
				}
			}
		}
	}
	return nil
}

// EqualCompositionRoot 校验两端 `composition_root` 一致（P1.2 只做相等性判定，
// 重算与固化留 P2.2/P3.3，见 `decisions.md#D-016` 的步骤边界）。
func EqualCompositionRoot(a, b string) error {
	if a == "" || b == "" || a != b {
		return ErrCompositionMismatch
	}
	return nil
}

func sigBytes(m map[string]any, key string) ([]byte, error) {
	v, ok := m[key]
	if !ok {
		return nil, fmt.Errorf("%w: 缺 %s", ErrMissingSig, key)
	}
	b, ok := v.([]byte)
	if !ok {
		return nil, fmt.Errorf("handshake: %s 类型应为 []byte", key)
	}
	if len(b) == 0 {
		return nil, fmt.Errorf("%w: %s 为空", ErrMissingSig, key)
	}
	return b, nil
}

func stripKeys(m map[string]any, keys ...string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		drop := false
		for _, dk := range keys {
			if k == dk {
				drop = true
				break
			}
		}
		if drop {
			continue
		}
		out[k] = v
	}
	return out
}

// BytesEqual 是字节相等的薄封装，避免各调用方自写实现漂移。
//
// 注意：实现是 `bytes.Equal`，**不是常量时间**。当前唯一调用方比较的是公钥
// （非秘密材料），短回路不构成可利用泄漏；若日后用于比较 MAC、密钥或口令摘要，
// 必须改用 `crypto/subtle.ConstantTimeCompare` 或 `hmac.Equal`，不得沿用本函数。
func BytesEqual(a, b []byte) bool {
	return bytes.Equal(a, b)
}

// SuiteAEAD 是 `hbs/8` 唯一接受的 AEAD 套件（§14.1.1）。
const SuiteAEAD = "aes256gcm"

// ErrSuiteNotDeclared 表示 `chosen` 里出现未声明套件或缺少套件字段。
var ErrSuiteNotDeclared = errors.New("handshake: chosen.aead 只接受 aes256gcm")

// ValidateSuite 校验 `challenge.chosen` 的套件字段：未声明一律拒绝，不做降级。
func ValidateSuite(chosen map[string]any) error {
	if chosen == nil {
		return ErrSuiteNotDeclared
	}
	aead, ok := chosen["aead"].(string)
	if !ok || aead != SuiteAEAD {
		return ErrSuiteNotDeclared
	}
	return nil
}
