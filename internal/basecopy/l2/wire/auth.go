package wire

// auth.go 只做握手四条消息的组包与验签调用，不做判定：
// 档位协商在 `handshakeorch`、签名口径在 `handshake`、能力摘要在 `capability`。
// 本文件里唯一"新"的口径是字段取值（hex/base64 编码与空值形态），逐条写在注释里。

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/capability"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/handshake"
)

var ErrHello = errors.New("wire: hello 不合法")

// BuildHello 组 `hello`（§6.2）。
//
// `node_pub` 用 hex：向量 `handshake/signature.json` 的 `hello.node_pub` 就是 hex，
// 而 `node_id` 是另一套派生（base32），两者不得混用。
// `eph_pub_c` 用 base64url（X25519 公钥是二进制，hex 会让 transcript 变长而无收益）。
func BuildHello(nodePubHex, profile, compRoot string, caps []capability.Capability, ephPub []byte, nonceC string) (map[string]any, error) {
	if nodePubHex == "" || profile == "" || compRoot == "" || nonceC == "" {
		return nil, fmt.Errorf("%w：node_pub/security_profile/composition_root/nonce_c 均必填", ErrHello)
	}
	if len(ephPub) != 32 {
		return nil, fmt.Errorf("%w：eph_pub_c 长度 %d", ErrHello, len(ephPub))
	}
	digest, err := capability.Digest(nodePubHex, caps)
	if err != nil {
		return nil, err
	}
	ids := make([]any, 0, len(caps))
	for _, c := range capability.Normalize(caps) {
		ids = append(ids, c.ID)
	}
	return map[string]any{
		"node_pub":          nodePubHex,
		"security_profile":  profile,
		"composition_root":  compRoot,
		"capability_digest": digest,
		"caps":              ids,
		"eph_pub_c":         base64.RawURLEncoding.EncodeToString(ephPub),
		"nonce_c":           nonceC,
		// Q-P19-8（`hbs/8`）：`hello` 自报协议版本。
		//
		// 为什么现在才补：签名材料首元素是**整个 hello 对象**（`SignChallenge(hubPriv, hello, unsigned)`），
		// 所以加一个键就自动进了签名——不需要"把 8 项列表改成 9 项"，但必须与 `resume` 同步升版，
		// 否则"续连被拒、退回全握手"这条退化路径会把混跑放过去（见 §14.1）。
		FieldProto: ProtoVersion,
		// F-10（hbs/9）：hello 上报程序版本，整对象进入签名材料。
		"app_version": AppVersion,
		"proposal":    map[string]any{"aead": []any{handshake.SuiteAEAD}},
	}, nil
}

// HelloProto 取 `hello` 自报的协议版本；缺失返回空串（老端侧）。
//
// 单独成一个函数而不是让调用方直接读 map：Hub 侧有两处要看它（认证入口与审计），
// 判据只能有一个取值口径（字段名 + 类型断言），写两遍迟早有一处读漏。
func HelloProto(hello map[string]any) string {
	s, _ := hello[FieldProto].(string)
	return s
}

// ChallengeFields 是组 `challenge` 所需的输入（§6.3）。
type ChallengeFields struct {
	SessionID string
	NonceS    string
	Epoch     int
	HubPubHex string
	EphPubS   []byte
	CompRoot  string
	// Need 取 `pair`（首次入网，需要配对码）或 `auth`（已登记设备，直接设备签名）。
	Need string
}

// BuildChallenge 组 `challenge` 并用 hub 私钥签名 `hub_sig`。
//
// 签名输入是 `hello` + `challenge_unsigned`：hello 在签名里，因此"换一份 hello 配
// 同一个 challenge"必然验不过。
func BuildChallenge(hubPriv ed25519.PrivateKey, hello map[string]any, f ChallengeFields) (map[string]any, error) {
	if f.SessionID == "" || f.NonceS == "" || f.HubPubHex == "" || f.Need == "" {
		return nil, fmt.Errorf("wire: challenge 缺 session_id/nonce_s/hub_pub/need")
	}
	if len(f.EphPubS) != 32 {
		return nil, fmt.Errorf("wire: eph_pub_s 长度 %d", len(f.EphPubS))
	}
	unsigned := map[string]any{
		"session_id":       f.SessionID,
		"nonce_s":          f.NonceS,
		"epoch":            f.Epoch,
		"hub_pub":          f.HubPubHex,
		"eph_pub_s":        base64.RawURLEncoding.EncodeToString(f.EphPubS),
		"composition_root": f.CompRoot,
		"chosen":           map[string]any{"aead": handshake.SuiteAEAD},
		"need":             f.Need,
	}
	sig, err := handshake.SignChallenge(hubPriv, hello, unsigned)
	if err != nil {
		return nil, err
	}
	full := map[string]any{}
	for k, v := range unsigned {
		full[k] = v
	}
	full["hub_sig"] = sig
	return full, nil
}

// BuildAuth 组 `auth` 并由设备私钥签名。
//
// `pairing_code`/`user_hint` 是 §6.3 冻结字段：已登记设备走 `need:"auth"` 时两者
// 传空串但仍然存在（键存在是契约形态，空值与"缺键"不同）。
func BuildAuth(nodePriv ed25519.PrivateKey, hello, challengeFull map[string]any, pairingCode, userHint string) (map[string]any, error) {
	unsigned := map[string]any{"pairing_code": pairingCode, "user_hint": userHint}
	sig, err := handshake.SignAuth(nodePriv, hello, challengeFull, unsigned)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"pairing_code": pairingCode,
		"user_hint":    userHint,
		"sig":          sig,
	}, nil
}

// VerifyChallenge 校验 `challenge.hub_sig`，并顺带校验 `chosen` 没有把 hello 的
// 提议降级（`ValidateChosen` 是抗降级判定，放在验签之后）。
func VerifyChallenge(hubPub ed25519.PublicKey, hello, challengeFull map[string]any) error {
	if err := handshake.VerifyChallenge(hubPub, hello, challengeFull); err != nil {
		return err
	}
	return handshake.ValidateChosen(hello, challengeFull)
}

// VerifyAuth 校验 `auth.sig`：只证设备持有私钥，不承载用户身份（I-USER）。
func VerifyAuth(nodePub ed25519.PublicKey, hello, challengeFull, authFull map[string]any) error {
	return handshake.VerifyAuth(nodePub, hello, challengeFull, authFull)
}

// VerifyWelcome 校验 `welcome.sig`。
func VerifyWelcome(hubPub ed25519.PublicKey, hello, challengeFull, authFull, welcomeFull map[string]any) error {
	return handshake.VerifyWelcome(hubPub, hello, challengeFull, authFull, welcomeFull)
}

// NormalizeSignatures 把签名字段恢复成 []byte。
//
// 为什么要这一步：`handshake` 的验签接口要求签名是 `[]byte`（它不替调用方做 base64
// 解码），而 JSON 线上表示只能是字符串。线上字符串到内存 []byte 的转换必须发生在
// **验签之前、且只有一处**；否则同一份消息在"发出去"与"验回来"时有两种形态，验签
// 会先在类型断言上失败，错误信息还会指向错误的方向。
func NormalizeSignatures(m map[string]any, keys ...string) error {
	for _, k := range keys {
		v, ok := m[k]
		if !ok {
			continue
		}
		switch t := v.(type) {
		case []byte:
			continue
		case string:
			b, err := base64.StdEncoding.DecodeString(t)
			if err != nil {
				b2, e2 := base64.RawURLEncoding.DecodeString(t)
				if e2 != nil {
					return fmt.Errorf("wire: %s 不是合法 base64: %v", k, err)
				}
				m[k] = b2
				continue
			}
			m[k] = b
		default:
			return fmt.Errorf("wire: %s 类型应为 []byte 或 base64 字符串", k)
		}
	}
	return nil
}

// NodePub 取 `hello.node_pub` 的 32 字节公钥。
func NodePub(hello map[string]any) (ed25519.PublicKey, error) {
	s, _ := hello["node_pub"].(string)
	if s == "" {
		return nil, fmt.Errorf("%w：缺 node_pub", ErrHello)
	}
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w：node_pub 不是 32 字节 hex", ErrHello)
	}
	return ed25519.PublicKey(b), nil
}

// ChallengeHubPub 取 `challenge.hub_pub` 的 32 字节公钥。
func ChallengeHubPub(challenge map[string]any) (ed25519.PublicKey, error) {
	s, _ := challenge["hub_pub"].(string)
	if s == "" {
		return nil, errors.New("wire: challenge 缺 hub_pub")
	}
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("wire: hub_pub 不是 32 字节 hex")
	}
	return ed25519.PublicKey(b), nil
}

// EphPub 取某条消息里的临时公钥字段（base64url）。
func EphPub(msg map[string]any, field string) ([]byte, error) {
	s, _ := msg[field].(string)
	if s == "" {
		return nil, fmt.Errorf("wire: 缺 %s", field)
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(b) != 32 {
		return nil, fmt.Errorf("wire: %s 不是 32 字节 base64url", field)
	}
	return b, nil
}
