package wire

// contract.go 组契约五步的 body（§7.2）。字段名逐字取 `contractexchange` 的必填表，
// 不在这里另写一份必填清单——校验一律调用 `contractexchange.ValidateStep`。

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/contractexchange"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/catalogroot"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// LabelAck 是 `contract/ack` 回签的签名域标签（《权威方案》§7.2，`hbs/8`）。
//
// 与三个握手标签同族、同一种拼接方式（`SHA256(JCS(parts))` 后直接拼标签字节）。
// 单独成标签而不是复用 `hbs-auth`：回签对象是"这份契约根 + 是否接受"，与连接
// 建立时的身份认证不是同一个事实，混用会让一次 auth 签名能冒充一次 ack。
const LabelAck = "hbs-ack"

// ErrAckSignature 表示 `contract/ack` 的 `sig` 不成立（缺失、非 base64 或验签失败）。
var ErrAckSignature = errors.New("wire: contract/ack 回签不成立")

// ContractRoot 计算 `session_contract_root`（《权威方案》§7.3 唯一口径）。
//
// 输入是本会话的 `visible_caps`（能力 id 数组）：去重、按 UTF-8 字节序排序后
// `SHA256(0x02 || JCS(array))`。两侧必须调用同一函数，避免"各算一遍、差一个字节
// 就永远 ack 不过"。
//
// P13.2 曾用 `scene_ref‖0x00‖contract_policy` 占位；`hbs/8` 起废止——§7.3 早已
// 定义了该根的算法，占位等于让实现与冻结契约各说一套。
func ContractRoot(visibleCaps []string) (string, error) {
	sum, err := catalogroot.SessionContractRoot(visibleCaps)
	if err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// AckMessage 计算回签材料：`SHA256(JCS([accepted, session_contract_root]))` 后拼
// `hbs-ack` 标签字节（§6.3 的 `+` 语义）。
func AckMessage(accepted bool, root string) ([]byte, error) {
	d, err := jcs.Hash([]any{accepted, root})
	if err != nil {
		return nil, err
	}
	msg := make([]byte, 0, len(d)+len(LabelAck))
	msg = append(msg, d[:]...)
	msg = append(msg, []byte(LabelAck)...)
	return msg, nil
}

// SignAck 生成 `contract/ack.sig`：base64 标准编码（RFC 4648 §4，含填充）。
func SignAck(priv ed25519.PrivateKey, accepted bool, root string) (string, error) {
	msg, err := AckMessage(accepted, root)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, msg)), nil
}

// VerifyAck 校验 `contract/ack.sig`；空串按缺失处理（`hbs/8` 起禁止）。
func VerifyAck(pub ed25519.PublicKey, accepted bool, root, sig string) error {
	if sig == "" {
		return ErrAckSignature
	}
	raw, err := base64.StdEncoding.DecodeString(sig)
	if err != nil {
		return ErrAckSignature
	}
	msg, err := AckMessage(accepted, root)
	if err != nil {
		return err
	}
	if !ed25519.Verify(pub, msg, raw) {
		return ErrAckSignature
	}
	return nil
}

// EmptyCatalogDigest 是"目录为空"的摘要：两侧都不下发目录条目时用它占位。
//
// 取值不在这里发明：直接用 `catalogroot.EmptyRoot()`（§7.3 空集域标签常量）。
// 两处各写一份 `hbs/8|catalog|empty` 就是第二事实源，标签一动必有一边漏改。
func EmptyCatalogDigest() string {
	return catalogroot.Format(catalogroot.EmptyRoot())
}

// SessionContractRoot 是五步共用的根。P13.2 由 Hub 在 `contract/open` 里给出初值，
// 直到 `contract/ready` 都不得变（变了就是"签的不是同一个契约"）。
//
// 取值不在这里发明算法：P13.2 取闭包的 `composition_root` 作为承载（闭包根是这条
// 连接能装什么能力面的全部依据，且已在 `closure.lock` 里可复算）。独立于闭包的
// session 根（含用户投影）属 P14/P15 的授权面，届时替换而不是叠加。
func OpenBody(sessionID, sceneRef string, policy contractexchange.Policy, hubCatalogDigest string, entries []any) map[string]any {
	if entries == nil {
		entries = []any{}
	}
	return map[string]any{
		"session_id":          sessionID,
		"scene_ref":           sceneRef,
		"contract_policy":     string(policy),
		"hub_catalog_digest":  hubCatalogDigest,
		"hub_catalog_entries": entries,
	}
}

// OfferBody 组 `contract/offer`（Node → Hub）。
func OfferBody(nodeCatalogDigest string, entries []any, nodeCaps []any, nonce string) map[string]any {
	if entries == nil {
		entries = []any{}
	}
	if nodeCaps == nil {
		nodeCaps = []any{}
	}
	return map[string]any{
		"node_catalog_digest":  nodeCatalogDigest,
		"node_catalog_entries": entries,
		"node_caps":            nodeCaps,
		"nonce":                nonce,
	}
}

// PlanBody 组 `contract/plan`（Hub → Node）。
//
// `degraded_reason` 允许显式 null，但键必须在（§7.2 契约形态）。
func PlanBody(v contractexchange.Verdict, push, pull, conflict, unknown []any, visible []any, degradedReason any) map[string]any {
	if push == nil {
		push = []any{}
	}
	if pull == nil {
		pull = []any{}
	}
	if conflict == nil {
		conflict = []any{}
	}
	if unknown == nil {
		unknown = []any{}
	}
	if visible == nil {
		visible = []any{}
	}
	return map[string]any{
		"verdict":         string(v),
		"push":            push,
		"pull":            pull,
		"conflict":        conflict,
		"unknown":         unknown,
		"visible_caps":    visible,
		"degraded_reason": degradedReason,
	}
}

// AckBody 组 `contract/ack`（Node → Hub）。
//
// `sig` 必填（`hbs/8`）：材料是 `[accepted, session_contract_root]`，标签 `hbs-ack`，
// 见 `SignAck`。空串只作为"旧版残留"被拒，不再是合法取值（§7.2）。
func AckBody(accepted bool, sig string, root string) map[string]any {
	return map[string]any{
		"accepted":              accepted,
		"sig":                   sig,
		"session_contract_root": root,
	}
}

// ReadyBody 组 `contract/ready`（Hub → Node）。
func ReadyBody(root string, visible []any, grantedByUser map[string]any, effective map[string]any, ttl int, hint string) map[string]any {
	if visible == nil {
		visible = []any{}
	}
	if grantedByUser == nil {
		grantedByUser = map[string]any{}
	}
	if effective == nil {
		effective = map[string]any{}
	}
	return map[string]any{
		"session_contract_root": root,
		"visible_caps":          visible,
		"granted_caps_by_user":  grantedByUser,
		"effective_caps_map":    effective,
		"ttl":                   ttl,
		"next_reconcile_hint":   hint,
	}
}

// Validate 是对 `contractexchange.ValidateStep` 的薄包装：步名到 Step 的映射只此一处，
// 避免两处各写一份字符串到枚举的转换。
func Validate(step string, body map[string]any) error {
	steps := map[string]contractexchange.Step{
		TypeContractOpen:  contractexchange.StepOpen,
		TypeContractOffer: contractexchange.StepOffer,
		TypeContractPlan:  contractexchange.StepPlan,
		TypeContractAck:   contractexchange.StepAck,
		TypeContractReady: contractexchange.StepReady,
	}
	s, ok := steps[step]
	if !ok {
		return fmt.Errorf("wire: 不是契约步骤 %q", step)
	}
	return contractexchange.ValidateStep(s, body)
}
