// Package claimguard 实现 P10.2 的三条铁律（《权威方案》§17.2「三条铁律」、I-REF）。
//
// 三条铁律逐条落成可判定动作，写入前一次判定、任一不过即拒：
//
//  1. **`evidence_refs` 为空即拒写**（`REFLECT_CLAIM_NO_EVIDENCE`）：反思不得凭感觉下结论。
//  2. **禁止 claim 以 claim 为证据**：允许 claim→claim，但**只允许深度 1**，且必须标 `derived`；
//     被引用的 claim 本身不得再 `derived`（否则"反思的反思"形成自证回环）。
//  3. **claim 只写派生分区**：目标分区必须是 `derived`，且不得触 `settings`/`prompt`/`caps`/
//     `authz` 面（触碰即 `CONFIG_FORBIDDEN`）。
//
// 本包只判定"能不能写"，不执行写：写动作仍由 Hub 的单写者路径完成（§10.3）。
package claimguard

import (
	"fmt"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/reflectevents"
)

// 派生分区名（写目标）。
const PartitionDerived = "derived"

// 禁止触碰的面（铁律 3）。
var forbiddenFaces = []string{"settings", "prompt", "caps", "authz", "capability", "grant"}

// 结论码：对外沿用 §14.3 既有码（`PROTO_BAD_REQUEST` / `CONFIG_FORBIDDEN`）。
const (
	CodeBadRequest      = "PROTO_BAD_REQUEST"
	CodeConfigForbidden = "CONFIG_FORBIDDEN"
)

// 失败细节（只进审计）。
const (
	DetailNoEvidence    = "REFLECT_CLAIM_NO_EVIDENCE"
	DetailClaimChain    = "REFLECT_CLAIM_SELF_EVIDENCE"
	DetailNotDerived    = "REFLECT_NOT_DERIVED_PARTITION"
	DetailForbiddenFace = "REFLECT_TOUCHES_RESERVED_FACE"
)

// Error 是拒写形态。
type Error struct {
	Code   string
	Detail string
	Msg    string
}

func (e *Error) Error() string {
	s := e.Code + ": " + e.Detail
	if e.Msg != "" {
		s += " " + e.Msg
	}
	return s
}

// KnownClaim 是账本里已存在的 claim（用于深度判定）。
type KnownClaim struct {
	ClaimID string
	Derived bool
}

// CheckWrite 判定一条 claim 能否写入 `partition`。
//
// `known` 是账本里已被接受的 claim 集合（按 claim_id 索引）；引用未登记 claim 视为形态错误
// （不能凭空引用一条不存在的结论当证据）。
func CheckWrite(c reflectevents.Claim, partition string, known []KnownClaim) error {
	// 铁律 1 先行：没有证据就不必再谈形态（直接按"拒写"报，而不是报字段格式）。
	if len(c.EvidenceRefs) == 0 {
		return &Error{Code: CodeBadRequest, Detail: DetailNoEvidence}
	}
	// 铁律 3 的"不得触保留面"也先于通用形态校验：`caps:<x>` 这类引用本身就不该出现。
	if touchesReserved(c) {
		return &Error{Code: CodeConfigForbidden, Detail: DetailForbiddenFace}
	}
	if err := reflectevents.ValidateClaim(c); err != nil {
		return err
	}
	if partition != PartitionDerived {
		return &Error{Code: CodeConfigForbidden, Detail: DetailNotDerived,
			Msg: "claim 只能写派生分区，实得 " + partition}
	}
	index := map[string]KnownClaim{}
	for _, k := range known {
		index[k.ClaimID] = k
	}
	claimRefs := 0
	for _, ref := range append(append([]string{}, c.EvidenceRefs...), c.TargetRefs...) {
		if !reflectevents.IsClaimRef(ref) {
			continue
		}
		claimRefs++
		id := strings.TrimPrefix(ref, "claim:")
		k, ok := index[id]
		if !ok {
			return &Error{Code: CodeBadRequest, Detail: DetailClaimChain,
				Msg: "引用了未登记的 claim " + id}
		}
		if k.Derived {
			// 被引用者本身已是"claims 的 claim"：再引用即是深度 2。
			return &Error{Code: CodeBadRequest, Detail: DetailClaimChain,
				Msg: "claim→claim 深度超过 1：" + id}
		}
	}
	if claimRefs > 0 && !c.Derived {
		return &Error{Code: CodeBadRequest, Detail: DetailClaimChain,
			Msg: "引用他条 claim 必须标 derived"}
	}
	return nil
}

// touchesReserved 检查 claim 的引用里是否夹带被保留面的路径（如 `caps:<x>`、`settings:<k>`）。
// 说明：`seq:`/`sha256:`/`claim:` 三类合法引用之外，任何指向保留面的字符串都算越界。
func touchesReserved(c reflectevents.Claim) bool {
	for _, ref := range append(append([]string{}, c.TargetRefs...), c.EvidenceRefs...) {
		lower := strings.ToLower(ref)
		for _, face := range forbiddenFaces {
			if strings.HasPrefix(lower, face+":") || strings.HasPrefix(lower, face+"/") {
				return true
			}
		}
	}
	for _, s := range []string{c.SuggestedAction} {
		lower := strings.ToLower(s)
		for _, face := range forbiddenFaces {
			if strings.Contains(lower, ":"+face+":") || strings.HasPrefix(lower, face+":") {
				return true
			}
		}
	}
	return false
}

// CheckVerdict 核对"声称的 verdict"与"机械复算结果"是否一致：
// claim 写 `hold` 而谓词不成立，或写 `clear` 而谓词成立，都视为伪造判定（同一 span 重放必须同判）。
func CheckVerdict(c reflectevents.Claim, holds bool) error {
	switch c.Verdict {
	case reflectevents.VerdictHold:
		if !holds {
			return fmt.Errorf("%s: REFLECT_VERDICT_MISMATCH 声称成立但复算不成立", CodeBadRequest)
		}
	case reflectevents.VerdictClear:
		if holds {
			return fmt.Errorf("%s: REFLECT_VERDICT_MISMATCH 声称清白但复算成立", CodeBadRequest)
		}
	case reflectevents.VerdictInconclusive:
		// 不确定：允许（谓词判不了的那部分才该交给 judge）。
		return nil
	}
	return nil
}
