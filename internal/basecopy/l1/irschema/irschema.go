// Package irschema 实现 P11.2 动作①②：能力无关 IR schema 的声明、摘要与闭包固化
// （《权威方案》§5.4、§16.1；帧形态 §14.4）。
//
// 结论前置：**IR 是能力无关的中间结果，schema 是它的唯一形态来源**。Hub 只写 slot，
// 不合成音频字节、不排屏幕布局、不生成厂商私有指令；把设备特定格式写进 schema 或写进 IR，
// 等于让基座替插件做渲染，能力下沉就此失效（§5.4 第二段、§15.3 回退口径）。
//
// 三条判定：
//
//  1. **slot 集合固定为五类**（`text`/`structured`/`media_ref`/`actions`/`speak_hint`），
//     未声明的 slot 名一律拒；`text` 恒写。
//  2. **摘要可复算**：`ir_schema_digest = sha256(JCS(schema 正文))`；场景声明 `result_ir.schema`
//     必须等于 schema 的 `id@version`，不符即 `COMPOSITION_MISMATCH`。
//  3. **边界必须显式关闭**：`hub_boundaries` 三项取值必须为 `forbidden`，缺一项或写成别的值即
//     拒——边界写成"约定"，就会在某个插件里变成"可以"。
//
// 边界：本包不读 `closure.json`、不进运行期热路径；`ir_schema_ref`/`ir_schema_digest` 由
// `closurebuild` 固化进 `closure.json`/`closure.lock`/`precompute.json`（动作②），运行期只读
// 固化值比对（`verify.go`）。IR 正文的审计口径在 `audit.go`。
package irschema

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// 五类 slot 名（§5.4 逐字）。
const (
	SlotText       = "text"
	SlotStructured = "structured"
	SlotMediaRef   = "media_ref"
	SlotActions    = "actions"
	SlotSpeakHint  = "speak_hint"
)

// 三条 Hub 边界（§5.4：Hub 不合成音频、不排布局、不产厂商私有指令）。
const (
	BoundaryAudioBytes     = "audio_bytes"
	BoundaryLayout         = "layout"
	BoundaryVendorCommands = "vendor_commands"
	BoundaryForbidden      = "forbidden"
)

// 结论码：复用 §14.3 已登记码，不新增协议码。
const (
	CodeCompositionMismatch = "COMPOSITION_MISMATCH"
	CodeConfigForbidden     = "CONFIG_FORBIDDEN"
	CodeOffloadRedline      = "OFFLOAD_REDLINE_VIOLATION"
)

// 归类码（detail，不进 `hbs/8`）。
const (
	DetailSchemaMalformed    = "IR_SCHEMA_MALFORMED"
	DetailSlotUnknown        = "IR_SCHEMA_SLOT_UNKNOWN"
	DetailSlotMissing        = "IR_SCHEMA_SLOT_MISSING"
	DetailBoundaryOpen       = "IR_SCHEMA_BOUNDARY_OPEN"
	DetailDeclMismatch       = "IR_SCHEMA_DECL_MISMATCH"
	DetailRequiredUnknown    = "IR_SCHEMA_REQUIRED_UNKNOWN"
	DetailRefMissing         = "IR_SCHEMA_REF_MISSING"
	DetailRefMismatch        = "IR_SCHEMA_REF_MISMATCH"
	DetailDigestMismatch     = "IR_SCHEMA_DIGEST_MISMATCH"
	DetailMediaNotDigest     = "IR_MEDIA_REF_NOT_DIGEST"
	DetailActionField        = "IR_ACTION_FIELD_UNKNOWN"
	DetailAudioInBody        = "IR_AUDIO_BYTES_IN_BODY"
	DetailRequiredSlotAbsent = "IR_REQUIRED_SLOT_ABSENT"
)

// Error 是 IR schema / IR 正文的拒绝形态。
type Error struct {
	Code   string
	Detail string
	Msg    string
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s(%s): %s", e.Code, e.Detail, e.Msg)
}

func mismatch(detail, format string, args ...any) error {
	return &Error{Code: CodeCompositionMismatch, Detail: detail, Msg: fmt.Sprintf(format, args...)}
}

func forbidden(detail, format string, args ...any) error {
	return &Error{Code: CodeConfigForbidden, Detail: detail, Msg: fmt.Sprintf(format, args...)}
}

func redline(detail, format string, args ...any) error {
	return &Error{Code: CodeOffloadRedline, Detail: detail, Msg: fmt.Sprintf(format, args...)}
}

// SlotDef 是一个 slot 的声明（`type` 是 IR 类型名，`fields` 仅对对象型 slot 有意义）。
type SlotDef struct {
	Type     string   `json:"type"`
	Required bool     `json:"required"`
	Fields   []string `json:"fields,omitempty"`
}

// Schema 是 `ir-schema.json` 的正文（§5.4 的 slot 集合与 §16.1 的 `result_ir.schema`）。
type Schema struct {
	Schema        string             `json:"schema"`
	ID            string             `json:"id"`
	Version       string             `json:"version"`
	Source        string             `json:"source,omitempty"`
	HubBoundaries map[string]string  `json:"hub_boundaries"`
	Slots         map[string]SlotDef `json:"slots"`
}

// Ref 返回 `result_ir.schema` 应声明的 `id@version`。
func (s Schema) Ref() string { return s.ID + "@" + s.Version }

// Parse 解析并校验 schema 正文：id/version 非空、slot 集合恰为五类、边界三项均 forbidden。
func Parse(raw []byte) (Schema, error) {
	var s Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		return Schema{}, forbidden(DetailSchemaMalformed, "ir-schema 解析失败：%v", err)
	}
	if strings.TrimSpace(s.ID) == "" || strings.TrimSpace(s.Version) == "" {
		return Schema{}, forbidden(DetailSchemaMalformed, "ir-schema 缺 id/version")
	}
	allowed := []string{SlotText, SlotStructured, SlotMediaRef, SlotActions, SlotSpeakHint}
	for _, name := range allowed {
		def, ok := s.Slots[name]
		if !ok {
			return Schema{}, forbidden(DetailSlotMissing, "ir-schema 缺 slot %q（五类 slot 恒在）", name)
		}
		if strings.TrimSpace(def.Type) == "" {
			return Schema{}, forbidden(DetailSchemaMalformed, "slot %q 缺 type", name)
		}
	}
	for name := range s.Slots {
		if !contains(allowed, name) {
			return Schema{}, forbidden(DetailSlotUnknown, "ir-schema 声明了未定义的 slot %q", name)
		}
	}
	if !s.Slots[SlotText].Required {
		return Schema{}, forbidden(DetailSchemaMalformed, "slot %q 必须是必需：text 是降级底线", SlotText)
	}
	for _, b := range []string{BoundaryAudioBytes, BoundaryLayout, BoundaryVendorCommands} {
		if s.HubBoundaries[b] != BoundaryForbidden {
			return Schema{}, forbidden(DetailBoundaryOpen,
				"hub_boundaries.%s 必须为 %q，实得 %q（边界写成约定就会被某个插件当成可以）",
				b, BoundaryForbidden, s.HubBoundaries[b])
		}
	}
	return s, nil
}

// Digest 返回 `sha256(JCS(schema 正文))`，供 lock 固化与运行期重算核对。
// 正文不含派生摘要字段，因此同一正文恒得同一摘要。
func Digest(s Schema) (string, error) {
	sum, err := jcs.Hash(s)
	if err != nil {
		return "", forbidden(DetailSchemaMalformed, "ir-schema 无法规范化：%v", err)
	}
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Locked 是固化进闭包的 IR schema 身份（动作②）：引用 + 正文字摘要。
type Locked struct {
	Ref    string `json:"ir_schema_ref"`
	Digest string `json:"ir_schema_digest"`
}

// RequireDigest 校验声明的摘要与按正文重算的值一致（防"引用没改、正文被换"）。
func RequireDigest(s Schema, declared string) error {
	if strings.TrimSpace(declared) == "" {
		return mismatch(DetailDigestMismatch, "缺 ir_schema_digest：正文未被锚定")
	}
	got, err := Digest(s)
	if err != nil {
		return err
	}
	if got != declared {
		return mismatch(DetailDigestMismatch, "ir_schema_digest 重算不符：声明 %s 实得 %s", declared, got)
	}
	return nil
}

// Lock 由场景声明 `result_ir` 与 schema 正文推出固化身份：
// `result_ir.schema` 必须等于 `id@version`，`required_slots` 必须是 schema 已声明的 slot。
// 任一条不成立即构建期拒绝——场景不能声明一份"本地没有"的 schema。
func Lock(sceneResultIR map[string]any, s Schema) (Locked, error) {
	if sceneResultIR == nil {
		return Locked{}, mismatch(DetailDeclMismatch, "场景缺 result_ir 声明")
	}
	ref, _ := sceneResultIR["schema"].(string)
	if ref != s.Ref() {
		return Locked{}, mismatch(DetailDeclMismatch,
			"result_ir.schema 应为 %q，实得 %q", s.Ref(), ref)
	}
	if raw, ok := sceneResultIR["required_slots"]; ok {
		list, err := stringList(raw)
		if err != nil {
			return Locked{}, mismatch(DetailDeclMismatch, "result_ir.required_slots: %v", err)
		}
		for _, name := range list {
			if _, ok := s.Slots[name]; !ok {
				return Locked{}, forbidden(DetailRequiredUnknown,
					"required_slots 含 schema 未声明的 slot %q", name)
			}
		}
	}
	d, err := Digest(s)
	if err != nil {
		return Locked{}, err
	}
	return Locked{Ref: s.Ref(), Digest: d}, nil
}

// RequiredOf 返回场景声明的必需 slot 列表（缺省时退化为 schema 的必需集合）。
func RequiredOf(sceneResultIR map[string]any, s Schema) []string {
	if raw, ok := sceneResultIR["required_slots"]; ok {
		if list, err := stringList(raw); err == nil && len(list) > 0 {
			return list
		}
	}
	out := []string{}
	for name, def := range s.Slots {
		if def.Required {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func stringList(raw any) ([]string, error) {
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("不是数组")
	}
	out := make([]string, 0, len(items))
	for i, item := range items {
		v, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("第 %d 项不是字符串", i)
		}
		out = append(out, v)
	}
	return out, nil
}
