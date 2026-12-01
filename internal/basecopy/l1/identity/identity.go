// Package identity 实现逐条 intent 的用户自证（I-USER / C25，《权威方案》§6.3、§10.1、§10.2）。
//
// 口径：
//   - `intent.user_sig = Ed25519(user_priv, SHA256(JCS(intent_core)) + "hbs-intent")`；
//   - `intent_core = {intent_id, method, params_digest, user_id, turn_id}`，`user_id` 在核内，
//     因此**签名覆盖声明本身**：签名后被改的声明一定验不过；
//   - 或 `intent.user_token`：IdP 签发、载荷 `{user_id, scope, exp, nonce}`，由 `idp_pub` 验签；
//   - 缺自证 → `AUTH_FAILED(USER_NOT_SELF_ASSERTED)`；自证主体与 intent 声明不符 → `AUTHZ_CROSS_USER`。
//
// **判定链（顺序即契约，P1.4 落地，见 `decisions.md#D-039`）**：
//
//  1. 取 intent 声明的 `user_id`；缺失即 `AUTH_FAILED(MISSING_USER_ID)`
//     ——不得用签名覆盖的 `core.user_id` 反补声明，否则"声明"失去意义；
//  2. 既无 `user_sig` 也无 `user_token` → `AUTH_FAILED(USER_NOT_SELF_ASSERTED)`；
//  3. 用 **声明 user_id 在 pin 表里的公钥** 验签（按声明查表，不按"手上有什么钥"）：
//     3a. 验签成立 → 通过。`user_id` 本就在核内、参与摘要，能在声明钥下验过，
//     就说明签的正是这个 `user_id`，无需再比第二遍；
//     3b. 验签不成立：若在 `node_pub` 下成立 → `AUTH_FAILED(USER_NOT_SELF_ASSERTED)`
//     （**设备代签**，I-USER 明令禁止，不能退化成 `BAD_SIGNATURE`）；
//     3c. 仍不成立：若在**另一个已 pin 用户**的钥下成立 → `AUTHZ_CROSS_USER`，
//     审计 `actor` 取签名主体（§10.2「A 声明 B、却用 A 的私钥签」的可判定形态）；
//     3d. 否则 `AUTH_FAILED(BAD_SIGNATURE)`。
//
// 3b/3c 是本步的定义性补充：只说"仅设备背书 → USER_NOT_SELF_ASSERTED"无法把**设备代签**
// 与**坏签名**分开，而两者处置不同（前者是策略违规、要按 `actor` 审计；后者是损坏或伪造）；
// 同理，"签名有效但主体不是声明者"若不识别，就只能报 `BAD_SIGNATURE`，`AUTHZ_CROSS_USER` 永远不可达。
//
// 篡改声明（签名后改 `user_id`）落在 3d：`user_id` 在核内，改它等于改摘要，任何钥都验不过——
// 这与 §10.2 末行"`user_id` 篡改 → `AUTH_FAILED` / `AUTHZ_CROSS_USER`"的第一种取值一致。
// 未 pin 的声明用户先于上述各步判定（`UNKNOWN_USER`）：pin 表缺项属闭包问题，不属伪造识别。
//
// `user_token.sig` 的标签 `"hbs-token"` 与覆盖范围已由 owner 按 Q-P14-1/Q-P13-2 采纳
// （`decisions.md#D-045`）：`SHA256(JCS(token_unsigned)) + "hbs-token"`，`token_unsigned =
// {user_id, scope, exp, nonce}`，已补入 §6.3 与 §7.8 冻结表。
//
// 令牌路径的 committed 向量与 scope 语义在 P7.3 落地：判定在本包（过期/重放/主体），
// scope 的授权面收窄在 `internal/l1/tokenscope`，两者由 `internal/l1/verifychain` 串成一条链，
// 向量见 `authz/chain.json`（`authz/identity.json` 仍只覆盖 `user_sig` 路径）。
package identity

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// LabelIntent 是 §7.8 冻结的 intent 签名标签。
const LabelIntent = "hbs-intent"

// LabelToken 是 user_token 的签名标签，§7.8 冻结项（D-045）。
const LabelToken = "hbs-token"

// 顶层码（§14.3，可外发）。
const (
	// CodeAuthFailed 是 §6.4「失败语义」的统一对外码：细节只进审计。
	CodeAuthFailed = "AUTH_FAILED"
	// CodeCrossUser 是 §10.2 明写的独立码（跨用户）。
	CodeCrossUser = "AUTHZ_CROSS_USER"
	// CodeBadRequest 用于信封本身不成形（缺必填字段）。
	CodeBadRequest = "PROTO_BAD_REQUEST"
)

// 审计细节（**只进审计，不外发**；§10.1/§10.2 括号内的写法即此层）。
const (
	DetailUserNotSelfAsserted    = "USER_NOT_SELF_ASSERTED"
	DetailBadSignature           = "BAD_SIGNATURE"
	DetailMissingUserID          = "MISSING_USER_ID"
	DetailUnknownUser            = "UNKNOWN_USER"
	DetailCoreIncomplete         = "INTENT_CORE_INCOMPLETE"
	DetailDeviceNotAuthenticated = "DEVICE_NOT_AUTHENTICATED"
	DetailTokenExpired           = "TOKEN_EXPIRED"
	DetailTokenReplayed          = "TOKEN_REPLAYED"
	DetailTokenMalformed         = "TOKEN_MALFORMED"
)

// Error 是一次自证判定的失败：`Code` 可外发，`Detail` 与 `Actor` 只进审计。
type Error struct {
	Code   string
	Detail string
	// Actor 是验签确定的自证主体；仅跨用户与设备代签两类填写，供审计归因（§10.2）。
	Actor string
	// Msg 是给人看的上下文，不参与判定。
	Msg string
}

func (e *Error) Error() string {
	s := e.Code
	if e.Detail != "" {
		s += ": " + e.Detail
	}
	if e.Actor != "" {
		s += "（actor=" + e.Actor + "）"
	}
	if e.Msg != "" {
		s += " " + e.Msg
	}
	return s
}

// Is 让 sentinel 错误可用 `errors.Is` 判定：只比 Code 与 Detail，
// 因此带 `actor`/`msg` 的具体错误仍能匹配到对应的 sentinel。
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	return e.Code == t.Code && e.Detail == t.Detail
}

// 判定结论的 sentinel（供 `errors.Is` 与门禁使用）。
var (
	// ErrNotSelfAsserted 对应 `AUTH_FAILED(USER_NOT_SELF_ASSERTED)`：无用户自证或设备代签。
	ErrNotSelfAsserted = &Error{Code: CodeAuthFailed, Detail: DetailUserNotSelfAsserted}
	// ErrCrossUser 对应 `AUTHZ_CROSS_USER`：自证主体与 intent 声明不符。
	ErrCrossUser = &Error{Code: CodeCrossUser}
	// ErrBadSignature 表示验签失败（既非设备代签，也非可识别的他人主体）。
	ErrBadSignature = &Error{Code: CodeAuthFailed, Detail: DetailBadSignature}
	// ErrMissingDeclaredUser 表示 intent 未声明 `user_id`。
	ErrMissingDeclaredUser = &Error{Code: CodeAuthFailed, Detail: DetailMissingUserID}
	// ErrUnknownUser 表示声明的 `user_id` 不在 pin 表内（fail-closed，不遍历其他钥）。
	ErrUnknownUser = &Error{Code: CodeAuthFailed, Detail: DetailUnknownUser}
	// ErrCoreIncomplete 表示 `intent_core` 字段不全。
	ErrCoreIncomplete = &Error{Code: CodeBadRequest, Detail: DetailCoreIncomplete}
	// ErrTokenExpired 表示令牌过期。
	ErrTokenExpired = &Error{Code: CodeAuthFailed, Detail: DetailTokenExpired}
	// ErrTokenReplayed 表示 nonce 重放。
	ErrTokenReplayed = &Error{Code: CodeAuthFailed, Detail: DetailTokenReplayed}
	// ErrTokenMalformed 表示令牌结构/编码不合法。
	ErrTokenMalformed = &Error{Code: CodeAuthFailed, Detail: DetailTokenMalformed}
	// ErrDeviceNotAuthenticated 表示设备层未通过（先 `auth.sig`、后 `user_sig`）。
	ErrDeviceNotAuthenticated = &Error{Code: CodeAuthFailed, Detail: DetailDeviceNotAuthenticated}
)

// Core 是 `intent_core`（§6.3）；字段序无关，JCS 负责规范化。
type Core struct {
	IntentID     string `json:"intent_id"`
	Method       string `json:"method"`
	ParamsDigest string `json:"params_digest"`
	UserID       string `json:"user_id"`
	TurnID       string `json:"turn_id"`
}

// CoreFromIntent 从 intent 对象抽出 `intent_core`；字段缺失即 ErrCoreIncomplete。
//
// 只取 §6.3 列出的五个字段：多余字段（如 `user_hint`、`user_sig`）**不参与**摘要，
// 否则"信封上多挂一个字段"就能改签名口径。
func CoreFromIntent(intent map[string]any) (Core, error) {
	str := func(k string) (string, error) {
		v, ok := intent[k].(string)
		if !ok || v == "" {
			return "", &Error{
				Code: CodeBadRequest, Detail: DetailCoreIncomplete,
				Msg: fmt.Sprintf("缺 %s", k),
			}
		}
		return v, nil
	}
	var c Core
	var err error
	if c.IntentID, err = str("intent_id"); err != nil {
		return Core{}, err
	}
	if c.Method, err = str("method"); err != nil {
		return Core{}, err
	}
	if c.ParamsDigest, err = str("params_digest"); err != nil {
		return Core{}, err
	}
	if c.UserID, err = str("user_id"); err != nil {
		return Core{}, err
	}
	if c.TurnID, err = str("turn_id"); err != nil {
		return Core{}, err
	}
	return c, nil
}

// CoreDigest 返回 `SHA256(JCS(intent_core))`——签名输入里标签之前的那 32 字节。
//
// 导出它是为了让向量能记录「现算摘要」，两侧各自复算即可逐字节比对：
// 任一侧 JCS 口径不同，记录的摘要就对不上，不必等到验签失败才发现。
func CoreDigest(c Core) ([]byte, error) {
	raw, err := jcs.Canonicalize(map[string]any{
		"intent_id":     c.IntentID,
		"method":        c.Method,
		"params_digest": c.ParamsDigest,
		"user_id":       c.UserID,
		"turn_id":       c.TurnID,
	})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	return sum[:], nil
}

func signedMessage(digest []byte, label string) []byte {
	msg := make([]byte, 0, len(digest)+len(label))
	msg = append(msg, digest...)
	return append(msg, []byte(label)...)
}

// SignIntent 用 `user_priv` 对 `intent_core` 签名。
func SignIntent(userPriv ed25519.PrivateKey, c Core) ([]byte, error) {
	if len(userPriv) != ed25519.PrivateKeySize {
		return nil, &Error{Code: CodeAuthFailed, Detail: DetailBadSignature, Msg: "user_priv 长度非法"}
	}
	d, err := CoreDigest(c)
	if err != nil {
		return nil, err
	}
	return ed25519.Sign(userPriv, signedMessage(d, LabelIntent)), nil
}

// VerifyIntent 用 `user_pub` 验证 `intent.user_sig`。
func VerifyIntent(userPub ed25519.PublicKey, c Core, sig []byte) error {
	if len(userPub) != ed25519.PublicKeySize {
		return &Error{Code: CodeAuthFailed, Detail: DetailBadSignature, Msg: "user_pub 长度非法"}
	}
	d, err := CoreDigest(c)
	if err != nil {
		return err
	}
	if !ed25519.Verify(userPub, signedMessage(d, LabelIntent), sig) {
		return ErrBadSignature
	}
	return nil
}

// Pin 是场景包 pin 的 `user_id → user_pub` 表：`user_id` 的权威性来自闭包，
// 不在运行期从对端动态取信（§10.1）。
type Pin map[string]ed25519.PublicKey

// Options 是自证判定所需的信任锚与外部状态。
type Options struct {
	// Pinned 是 `user_id → user_pub`；声明用户不在表内即 `UNKNOWN_USER`（fail-closed）。
	Pinned Pin
	// NodePub 是设备公钥，**只用于识别"设备代签"**，永不作为用户身份的依据（I-USER）。
	NodePub ed25519.PublicKey
	// IDPPub 是 `user_token` 的验签信任锚；必须在闭包中 pin，不从对端动态取信（§10.1）。
	IDPPub ed25519.PublicKey
	// Now 为判定时间。
	Now time.Time
	// NonceSeen 返回该 nonce 是否已被使用；为 nil 时不判重放（调用方须自行维护重放窗）。
	NonceSeen func(nonce string) bool
}

// Actor 是自证通过后的权威身份。
type Actor struct {
	UserID string
	Via    string // "user_sig" | "user_token"
	Scope  []string
	// Nonce 是 `user_token` 的 nonce（`user_sig` 路径为空），供吊销表按 `(user_id, nonce)`
	// 定位单张令牌（P7.3 `internal/l1/revocation`）；本字段只在本进程内流转，不进任何帧。
	Nonce string
}

// SelfAssert 执行用户自证：先设备、后用户的两层验签中，本函数只承担用户层。
// 判定顺序见包注释第 1–3 步。
func SelfAssert(intent map[string]any, opt Options) (Actor, error) {
	declared, _ := intent["user_id"].(string)
	if declared == "" {
		return Actor{}, ErrMissingDeclaredUser
	}
	sigRaw, hasSig := intent["user_sig"].(string)
	_, hasTok := intent["user_token"]
	if hasSig && sigRaw != "" {
		return assertBySig(intent, declared, sigRaw, opt)
	}
	if !hasTok {
		return Actor{}, ErrNotSelfAsserted
	}
	// 两者同时出现时以 user_sig 为准，令牌仅作补充（不允许互相救活）。
	return assertByToken(intent, declared, opt)
}

func assertBySig(intent map[string]any, declared, sigRaw string, opt Options) (Actor, error) {
	// 按**声明**查表：不按"手上有什么钥"验，否则 A 的钥可以为 B 的声明背书。
	pub, ok := opt.Pinned[declared]
	if !ok {
		return Actor{}, ErrUnknownUser
	}
	core, err := CoreFromIntent(intent)
	if err != nil {
		return Actor{}, err
	}
	sig, err := base64.StdEncoding.DecodeString(sigRaw)
	if err != nil {
		return Actor{}, &Error{Code: CodeAuthFailed, Detail: DetailBadSignature, Msg: "user_sig 非 base64 标准编码"}
	}
	digest, err := CoreDigest(core)
	if err != nil {
		return Actor{}, err
	}
	msg := signedMessage(digest, LabelIntent)

	// 1. 声明钥验签成立即通过。注意此处无需再比 `core.user_id` 与声明：
	//    `user_id` 本就在核内、参与摘要，能在声明钥下验过就说明签的就是这个 `user_id`。
	if ed25519.Verify(pub, msg, sig) {
		return Actor{UserID: declared, Via: "user_sig"}, nil
	}
	// 2. 设备代签：签名在 node_pub 下成立 → I-USER 明令拒绝，且不得退化成 BAD_SIGNATURE。
	if len(opt.NodePub) == ed25519.PublicKeySize && ed25519.Verify(opt.NodePub, msg, sig) {
		return Actor{}, &Error{
			Code: CodeAuthFailed, Detail: DetailUserNotSelfAsserted, Actor: "device",
			Msg: "user_sig 由设备私钥签出，设备不得代签用户身份",
		}
	}
	// 3. 跨用户：签名在**另一个已 pin 用户**的钥下成立 → 主体可判定，审计归因到它。
	//    这是 §10.2「A 的 intent 声明 B 的 user_id、而 user_sig 由 A 的私钥签」的可判定形态。
	if uid, ok := resolveSigner(opt, declared, msg, sig); ok {
		return Actor{}, &Error{
			Code: CodeCrossUser, Actor: uid,
			Msg: "签名主体与 intent 声明的 user_id 不符",
		}
	}
	return Actor{}, ErrBadSignature
}

// MaxPinScan 是"签名主体识别"一次最多试探的已 pin 用户数。
//
// 该试探只在声明钥验签**已失败**后发生，且共用同一个 `SHA256(JCS(core))`——
// 不重算摘要、不落盘，仅做若干次 Ed25519 验签。设上限是为了让 pin 表异常膨胀时
// 不会把失败路径变成热路径；超限即按 `BAD_SIGNATURE` 处理（拒绝结论不变，只少一条审计归因）。
const MaxPinScan = 32

// resolveSigner 在同一 digest 上试探其余已 pin 用户，返回能验过的那一位。
// 按 `user_id` 字典序试探，保证同一输入得到同一 `actor`（审计可复现）。
func resolveSigner(opt Options, declared string, msg, sig []byte) (string, bool) {
	if len(opt.Pinned) < 2 {
		return "", false
	}
	ids := make([]string, 0, len(opt.Pinned))
	for uid := range opt.Pinned {
		if uid != declared {
			ids = append(ids, uid)
		}
	}
	sort.Strings(ids)
	if len(ids) > MaxPinScan {
		ids = ids[:MaxPinScan]
	}
	for _, uid := range ids {
		key := opt.Pinned[uid]
		if len(key) == ed25519.PublicKeySize && ed25519.Verify(key, msg, sig) {
			return uid, true
		}
	}
	return "", false
}

func assertByToken(intent map[string]any, declared string, opt Options) (Actor, error) {
	tok, err := VerifyToken(opt, intent["user_token"])
	if err != nil {
		return Actor{}, err
	}
	if tok.UserID != declared {
		return Actor{}, &Error{
			Code: CodeCrossUser, Actor: tok.UserID,
			Msg: "令牌主体与 intent 声明的 user_id 不符",
		}
	}
	return Actor{UserID: declared, Via: "user_token", Scope: tok.Scope, Nonce: tok.Nonce}, nil
}

// Token 是 `user_token` 载荷（§10.1）。
type Token struct {
	UserID string   `json:"user_id"`
	Scope  []string `json:"scope"`
	Exp    int64    `json:"exp"`
	Nonce  string   `json:"nonce"`
}

// VerifyToken 校验 `user_token`：标签签名 + 过期 + 重放。
// `tokRaw` 为 L3 适配后的 JCS 形态对象（含 `sig`），或 base64 标准编码的同一对象。
//
// **不判 `user_id` 与声明是否一致**：那是 `assertByToken` 的职责，
// 本函数只回答"这张令牌是不是 `idp_pub` 签的、有没有过期"。
func VerifyToken(opt Options, tokRaw any) (Token, error) {
	var obj map[string]any
	switch v := tokRaw.(type) {
	case map[string]any:
		obj = v
	case string:
		raw, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return Token{}, &Error{Code: CodeAuthFailed, Detail: DetailTokenMalformed, Msg: "user_token 非 base64 标准编码"}
		}
		if err := json.Unmarshal(raw, &obj); err != nil {
			return Token{}, &Error{Code: CodeAuthFailed, Detail: DetailTokenMalformed, Msg: "user_token 不是 JCS 对象"}
		}
	default:
		return Token{}, &Error{Code: CodeAuthFailed, Detail: DetailTokenMalformed, Msg: "user_token 类型不支持"}
	}
	sigRaw, _ := obj["sig"].(string)
	if sigRaw == "" {
		return Token{}, &Error{Code: CodeAuthFailed, Detail: DetailTokenMalformed, Msg: "user_token 缺 sig"}
	}
	unsigned := map[string]any{}
	for k, v := range obj {
		if k != "sig" {
			unsigned[k] = v
		}
	}
	raw, err := jcs.Canonicalize(unsigned)
	if err != nil {
		return Token{}, err
	}
	sum := sha256.Sum256(raw)
	sig, err := base64.StdEncoding.DecodeString(sigRaw)
	if err != nil {
		return Token{}, &Error{Code: CodeAuthFailed, Detail: DetailTokenMalformed, Msg: "user_token.sig 非 base64 标准编码"}
	}
	if len(opt.IDPPub) != ed25519.PublicKeySize || !ed25519.Verify(opt.IDPPub, signedMessage(sum[:], LabelToken), sig) {
		if len(opt.IDPPub) != ed25519.PublicKeySize {
			return Token{}, &Error{Code: CodeAuthFailed, Detail: DetailTokenMalformed, Msg: "idp_pub 长度非法"}
		}
		return Token{}, ErrBadSignature
	}
	tok := Token{UserID: asString(unsigned["user_id"])}
	tok.Scope = asStringSlice(unsigned["scope"])
	tok.Exp = asInt64(unsigned["exp"])
	tok.Nonce = asString(unsigned["nonce"])
	if tok.UserID == "" {
		return Token{}, &Error{Code: CodeAuthFailed, Detail: DetailTokenMalformed, Msg: "user_token 缺 user_id"}
	}
	if !opt.Now.IsZero() && tok.Exp > 0 && opt.Now.Unix() >= tok.Exp {
		return Token{}, ErrTokenExpired
	}
	if opt.NonceSeen != nil && tok.Nonce != "" && opt.NonceSeen(tok.Nonce) {
		return Token{}, ErrTokenReplayed
	}
	return tok, nil
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

// asStringSlice 接受两种形态：JSON 解出的 `[]any` 与 L3 适配器构造的 `[]string`。
// 只收字符串元素，非字符串元素视为无效项丢弃（scope 宁少不多，fail-closed）。
func asStringSlice(v any) []string {
	switch xs := v.(type) {
	case []any:
		out := make([]string, 0, len(xs))
		for _, x := range xs {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		out := make([]string, 0, len(xs))
		out = append(out, xs...)
		return out
	}
	return nil
}

func asInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return int64(n)
	case int:
		return int64(n)
	}
	return 0
}

// VerifyChain 串起两层验签：设备层结论由调用方给出（握手已验 `auth.sig`），用户层由 SelfAssert 完成。
//
// 顺序不可交换：设备层未过时不得进入用户层——否则"未认证设备"的 `user_sig` 会被单独采信。
func VerifyChain(deviceOK bool, intent map[string]any, opt Options) (Actor, error) {
	if !deviceOK {
		return Actor{}, ErrDeviceNotAuthenticated
	}
	return SelfAssert(intent, opt)
}
