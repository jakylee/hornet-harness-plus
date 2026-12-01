// P11.1 动作②③：`capability_digest` 绑定 `node_pub`、随 `hello.capabilities[]` 进 transcript，
// 以及 `capability/announce` 帧与能力漂移的判定形态（《权威方案》§5.3、§6.2–§6.3、§14.4）。
//
// 结论前置：**摘要的作用是"锚住清单"，不是"给清单加签名"**。签名证"谁报的"，摘要证"报的是哪一份"；
// 两者缺一都不足以让 Hub 相信"这台设备现在确实能做这些事"。
//
// 四条判定：
//
//  1. **绑定 `node_pub`**：摘要输入含 `node_pub`，因此同一份清单挂在不同设备上必然得到不同摘要——
//     "把别人的能力清单贴到自己头上"当场露馅。
//  2. **重算不符即 fail-closed**：`hello.capability_digest` 与按 `capabilities[]` 重算的值不符 →
//     `AUTH_FAILED(CAPABILITY_DIGEST_MISMATCH)`，不降级、不"先连上再对账"（§6.2）。
//  3. **进 transcript、不进 `composition_root`**：能力属运行事实（绑定 `node_pub`），
//     部署事实是闭包与 `composition_root`；混进去等于让"设备换了个能力"影响部署指纹（§6.3、§5.3）。
//  4. **漂移只触发 reconcile**：`capability_digest` 变化 → `reason:"capability_drift"` 的
//     `contract/reconcile`，不直接改能力面 `effective_caps`、不冻结 cap（C12/I4，§7.6）。
package capability

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// 归类码（detail，不进 `hbs/8`；`CAPABILITY_DIGEST_MISMATCH` 本身是 §14.3 已登记码）。
const (
	DetailDigestMissing  = "CAPABILITY_DIGEST_MISSING"
	DetailDigestMismatch = "CAPABILITY_DIGEST_MISMATCH"
	DetailAnnounceSig    = "CAPABILITY_ANNOUNCE_UNSIGNED"
	DetailDriftFreezes   = "CAPABILITY_DRIFT_FREEZES_CAPS"
)

// 能力漂移的 reconcile 归因值（§7.6 逐字）。
const DriftReason = "capability_drift"

// digestInput 是摘要的规范化输入：清单 + 设备身份锚点。
type digestInput struct {
	NodePub      string       `json:"node_pub"`
	Capabilities []Capability `json:"capabilities"`
}

// Digest 返回 `capability_digest`：`sha256(JCS({node_pub, capabilities 规范化}))`。
// `node_pub` 为空即拒——没有锚点的摘要无法证明"这份清单属于这台设备"。
func Digest(nodePub string, caps []Capability) (string, error) {
	if strings.TrimSpace(nodePub) == "" {
		return "", schema(DetailDigestMissing, "node_pub 为空：能力清单必须绑定设备身份")
	}
	if err := ValidateAll(caps); err != nil {
		return "", err
	}
	sum, err := jcs.Hash(digestInput{NodePub: nodePub, Capabilities: Normalize(caps)})
	if err != nil {
		return "", schema(DetailDeclareMalformed, "能力清单无法规范化："+err.Error())
	}
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Verify 校验"声明摘要与按清单重算的值一致"。`claimed` 为空按缺失拒（不默认放行）。
func Verify(nodePub string, caps []Capability, claimed string) error {
	if strings.TrimSpace(claimed) == "" {
		return &Error{Code: CodeAuthFailed, Detail: DetailDigestMissing,
			Msg: "hello.capability_digest 缺失"}
	}
	got, err := Digest(nodePub, caps)
	if err != nil {
		return err
	}
	if got != claimed {
		return &Error{Code: CodeAuthFailed, Detail: DetailDigestMismatch,
			Msg: fmt.Sprintf("capability_digest 重算不符：声明 %s 实得 %s", claimed, got)}
	}
	return nil
}

// TranscriptFields 返回必须被握手 transcript 覆盖的能力相关字段（§6.2）。
// 只回字段名、不回摘要值：值由 `Digest` 现算，避免第二事实源。
func TranscriptFields() []string {
	return []string{"node_pub", "capabilities", "capability_digest"}
}

// InCompositionRoot 恒为 false：能力摘要属运行事实，不并入部署事实（§5.3、§6.3）。
func InCompositionRoot() bool { return false }

// Announce 是 `capability/announce` 帧级形态（§14.4）：可内嵌 `hello`，或走 control 通道。
type Announce struct {
	NodePub          string       `json:"node_pub"`
	Capabilities     []Capability `json:"capabilities"`
	CapabilityDigest string       `json:"capability_digest"`
	Sig              string       `json:"sig"`
}

// BuildAnnounce 装配 announce 帧：先校验清单、再算摘要，摘要不接受调用方传入（防"报一份、算另一份"）。
func BuildAnnounce(nodePub string, caps []Capability, sig string) (Announce, error) {
	d, err := Digest(nodePub, caps)
	if err != nil {
		return Announce{}, err
	}
	return Announce{NodePub: nodePub, Capabilities: Normalize(caps), CapabilityDigest: d, Sig: sig}, nil
}

// VerifyAnnounce 校验 announce 帧：签名为空即拒（无签名的能力声明不可信），
// 清单形状与摘要重算必须一致。
func VerifyAnnounce(a Announce) error {
	if strings.TrimSpace(a.Sig) == "" {
		return &Error{Code: CodeAuthFailed, Detail: DetailAnnounceSig,
			Msg: "capability/announce 缺 sig：能力声明必须由设备签名"}
	}
	return Verify(a.NodePub, a.Capabilities, a.CapabilityDigest)
}

// Drift 是能力漂移的判定结果。`Changed` 为真时只走 reconcile：
// `ReconcileOnly=true`、`FreezeCaps=false`，授权面不动。
type Drift struct {
	Changed       bool
	Reason        string
	ReconcileOnly bool
	FreezeCaps    bool
}

// Compare 比较两次声明的摘要，返回漂移判定。
// 摘要相同即无漂移；不同则归因 `capability_drift` 并只重算 `render plan`——
// "设备加了个摄像头"不该冻结用户已授的 cap（C12）。
func Compare(oldDigest, newDigest string) Drift {
	if oldDigest == newDigest {
		return Drift{Changed: false}
	}
	return Drift{Changed: true, Reason: DriftReason, ReconcileOnly: true, FreezeCaps: false}
}

// ApplyDrift 把漂移判定落到"可执行动作"：返回是否应触发 reconcile。
// 若调用方强行要求冻结 cap，本包直接拒（`CAPABILITY_DRIFT_FREEZES_CAPS`），
// 不让"漂移"变成"降权"的别名。
func ApplyDrift(d Drift, freezeCaps bool) (reconcile bool, err error) {
	if freezeCaps {
		return false, &Error{Code: CodeSchemaIncompatible, Detail: DetailDriftFreezes,
			Msg: "能力漂移不得冻结 cap：授权面变化只由契约与授权求值决定"}
	}
	if !d.Changed {
		return false, nil
	}
	if !d.ReconcileOnly || d.FreezeCaps || d.Reason != DriftReason {
		return false, &Error{Code: CodeSchemaIncompatible, Detail: DetailDriftFreezes,
			Msg: "漂移判定形态非法：必须只触发 capability_drift 的 reconcile"}
	}
	return true, nil
}
