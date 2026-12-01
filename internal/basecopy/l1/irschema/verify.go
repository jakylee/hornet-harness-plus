// P11.2 动作③：`render_plan_basis.ir_schema_ref` 的握手校验（《权威方案》§6.2、§14.4「render/plan」）。
//
// 结论前置：**IR schema 引用必须命中本地闭包，否则不得进入 `CONTRACT_READY`**。
// `render plan` 是按 schema 逐 slot 决策的；引用对不上本地 schema，决策依据就是别人的 schema，
// 后面每条分派都可能在错误形态上成立（§5.4、§6.2）。
//
// 三条判定：
//
//  1. `welcome.render_plan_basis.ir_schema_ref` 必须给出；缺即 `COMPOSITION_MISMATCH(IR_SCHEMA_REF_MISSING)`。
//  2. 引用必须与本地闭包固化的 `ir_schema_ref` 逐字相同；不同即 `IR_SCHEMA_REF_MISMATCH`。
//  3. 正文摘要若同时上报，必须与固化值一致；不一致即 `IR_SCHEMA_DIGEST_MISMATCH`。
//
// 边界：本包只判"能不能进 `CONTRACT_READY`"，不做状态迁移，也不改能力面；
// 迁移由调用方在拿到 `ContractReady=true` 后才允许（§6.3 状态机）。
package irschema

import "strings"

// Phase 是握手阶段名（只用到与 IR schema 相关的那一档）。
const PhaseContractReady = "CONTRACT_READY"

// RenderPlanBasis 是 `welcome.render_plan_basis` 中与 IR schema 相关的部分（§6.2）。
type RenderPlanBasis struct {
	IRSchemaRef    string `json:"ir_schema_ref"`
	IRSchemaDigest string `json:"ir_schema_digest,omitempty"`
}

// Gate 是一次握手准入判定：`ContractReady` 为假时调用方**不得**迁移到 `CONTRACT_READY`。
type Gate struct {
	ContractReady  bool   `json:"contract_ready"`
	Phase          string `json:"phase"`
	IRSchemaRef    string `json:"ir_schema_ref"`
	IRSchemaDigest string `json:"ir_schema_digest"`
}

// EnterContractReady 判定"依据 `render_plan_basis` 能否进入 `CONTRACT_READY`"。
// 任一条不通即返回 `Gate{ContractReady:false}` 与非 nil 错误；错误码是 `COMPOSITION_MISMATCH`。
func EnterContractReady(basis RenderPlanBasis, locked Locked) (Gate, error) {
	ref := strings.TrimSpace(basis.IRSchemaRef)
	if ref == "" {
		return Gate{ContractReady: false, Phase: PhaseContractReady, IRSchemaRef: locked.Ref, IRSchemaDigest: locked.Digest},
			mismatch(DetailRefMissing, "welcome.render_plan_basis 缺 ir_schema_ref：render plan 无依据")
	}
	if ref != locked.Ref {
		return Gate{ContractReady: false, IRSchemaRef: locked.Ref, IRSchemaDigest: locked.Digest},
			mismatch(DetailRefMismatch, "ir_schema_ref 未命中本地闭包：basis %q，本地 %q", ref, locked.Ref)
	}
	if d := strings.TrimSpace(basis.IRSchemaDigest); d != "" && d != locked.Digest {
		return Gate{ContractReady: false, IRSchemaRef: locked.Ref, IRSchemaDigest: locked.Digest},
			mismatch(DetailDigestMismatch, "ir_schema_digest 与本地闭包不符：basis %s，本地 %s", d, locked.Digest)
	}
	return Gate{ContractReady: true, Phase: PhaseContractReady, IRSchemaRef: locked.Ref, IRSchemaDigest: locked.Digest}, nil
}
