// Package pluginsignature 实现 P6.1 的 L3 插件签名**强制**校验。
//
// 口径来源：《权威方案》§15.1（manifest 的 integrity.sha256/signer 进 lock，安装期校验）、
// §22 S6 与 `decisions.md#D-061`（owner 裁决：**P6 起即强制**，BLOCK_SIGNATURE_INVALID
// 直接拒，不设"首期 warn、P6 后强制"观察期）。
//
// 职责边界：本包只判**签名完整性**（内容摘要 / 信任签名者 / 签名 token 三者相符），
// 不判声明形状（归 blockmanifest）、不判依赖可解（归 blocksolver）、不判装载顺序
// （归 pluginloader）。任何一项不符即 fail-closed：整批装载不发生，不静默跳过。
//
// 与 hbs/8 的关系：BLOCK_SIGNATURE_INVALID 是 §2.3/§19.4 既有构建期门禁码，
// 本包只移强制时点、不改码语义，不动冻结字节与冻结 19 批次。
package pluginsignature

// source: hornet-base internal/l1/pluginsignature（逐字复制，仅 import 前缀按规范改写）

import (
	"crypto/sha256"
	"encoding/hex"
)

const (
	CodeOK               = "OK"
	CodeSignatureInvalid = "BLOCK_SIGNATURE_INVALID"
)

// 拒绝理由（写进 Report.Reason，便于 doctor 与门禁定位；不影响错误码）。
const (
	ReasonMissing = "integrity_missing"
	ReasonDigest  = "digest_mismatch"
	ReasonSigner  = "signer_untrusted"
	ReasonSig     = "signature_mismatch"
)

// 域标签：签名 token 与内容摘要各自独立，避免互相顶替（同 P4.2 分标签派生口径）。
const (
	contentTag = "hbs/8|plugin|content|"
	sigTag     = "hbs/8|plugin|sig|"
)

// Integrity 是 §15.1 manifest 的完整性三元组。
type Integrity struct {
	SHA256 string `json:"sha256"` // 内容摘要 sha256:<64hex>
	Signer string `json:"signer"` // 签名者标识（须在信任锚列表）
	Sig    string `json:"sig"`    // 签名 token
}

// Input 是一次签名校验的声明式输入。
type Input struct {
	PluginID       string    `json:"plugin_id"`
	Content        string    `json:"content"` // 参与内容摘要的确定性标识
	Integrity      Integrity `json:"integrity"`
	TrustedSigners []string  `json:"trusted_signers"` // 信任锚（构建期固化）
}

// Report 是校验结论。Code 非 OK 时装载动作整批不发生。
type Report struct {
	Code   string `json:"code"`
	Reason string `json:"reason,omitempty"`
}

// ContentDigest 返回插件内容的确定性摘要。
func ContentDigest(content string) string {
	sum := sha256.Sum256([]byte(contentTag + content))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ExpectedSig 返回给定摘要与签名者的确定性签名 token。
// 真实部署由签名私钥产生；向量用该确定性模型使 A/B 两侧独立可复算。
func ExpectedSig(sha256Digest, signer string) string {
	sum := sha256.Sum256([]byte(sigTag + signer + "|" + sha256Digest))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Verify 对一份 L3 manifest 的完整性声明做强制校验。
//
// 判定顺序固定（fail-closed，先缺字段、再摘要、再签名者、最后 token），
// 保证同一输入只有唯一结论，不出现"既摘要不符又签名者不信任"的歧义报告。
func Verify(in Input) Report {
	if in.Integrity.SHA256 == "" || in.Integrity.Signer == "" || in.Integrity.Sig == "" {
		return Report{Code: CodeSignatureInvalid, Reason: ReasonMissing}
	}
	if want := ContentDigest(in.Content); in.Integrity.SHA256 != want {
		return Report{Code: CodeSignatureInvalid, Reason: ReasonDigest}
	}
	trusted := false
	for _, s := range in.TrustedSigners {
		if s == in.Integrity.Signer {
			trusted = true
			break
		}
	}
	if !trusted {
		return Report{Code: CodeSignatureInvalid, Reason: ReasonSigner}
	}
	if want := ExpectedSig(in.Integrity.SHA256, in.Integrity.Signer); in.Integrity.Sig != want {
		return Report{Code: CodeSignatureInvalid, Reason: ReasonSig}
	}
	return Report{Code: CodeOK}
}
