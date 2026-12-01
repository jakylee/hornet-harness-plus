// P11.2 动作④：IR 正文不入审计，只记 `result_ir_digest` 与 slot 列表（《权威方案》§5.4 第三段、§9.3）。
//
// 结论前置：**审计记的是"发生过什么形态"，不是"内容是什么"**。IR 正文可能含用户原话、
// 结构化业务数据与媒体引用；把正文写进审计等于把会话内容永久留档，与"正文不入审计"直接冲突。
//
// 四条判定：
//
//  1. **只留摘要与 slot 名**：`Record` 不含任何 slot 值；`HasBody()` 恒 false。
//  2. **必需 slot 恒在**：schema 标 `required` 的 slot 缺失即拒（`IR_REQUIRED_SLOT_ABSENT`）。
//  3. **未声明 slot 恒拒**：IR 出现 schema 之外的 slot 名即拒（否则 schema 失去约束力）。
//  4. **能力无关边界**：`media_ref` 只收 blob 摘要、`actions` 只收已声明字段、正文任何一层出现
//     音频字节类键即 `OFFLOAD_REDLINE_VIOLATION`（Hub 不合成音频，§5.4）。
//
// 边界：本包不做敏感字段脱敏，只保证正文不落审计；字段级保护由 L2 声明（§9.3），
// 审批人拿走的是 `Record`，拿不到正文。
package irschema

import (
	"encoding/hex"
	"sort"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// IR 是 `result/ir` 帧的能力无关正文（§14.4：`{turn_id, scene_ref, slots:[...], ir_digest, user_id}`）。
type IR struct {
	TurnID    string         `json:"turn_id"`
	UserID    string         `json:"user_id"`
	SceneRef  string         `json:"scene_ref"`
	SchemaRef string         `json:"schema_ref"`
	Slots     map[string]any `json:"slots"`
}

// Record 是审计里与 IR 相关的全部内容：摘要 + slot 名 + L2 受保护 slot 名。
type Record struct {
	TurnID         string   `json:"turn_id"`
	UserID         string   `json:"user_id"`
	SceneRef       string   `json:"scene_ref"`
	SchemaRef      string   `json:"schema_ref"`
	ResultIRDigest string   `json:"result_ir_digest"`
	Slots          []string `json:"slots"`
	ProtectedSlots []string `json:"protected_slots,omitempty"`
}

// HasBody 恒为 false：`Record` 结构里没有任何 slot 值字段，正文不可能随审计落盘。
func (r Record) HasBody() bool { return false }

// AuditOf 校验 IR 正文并按 §5.4 生成只含摘要的审计记录。
// `protected` 是 L2 声明的受保护字段名（§9.3），只用于标注 slot 名，不读值。
func AuditOf(ir IR, s Schema, protected []string) (Record, error) {
	if strings.TrimSpace(ir.TurnID) == "" || strings.TrimSpace(ir.SceneRef) == "" {
		return Record{}, forbidden(DetailSchemaMalformed, "IR 缺 turn_id/scene_ref")
	}
	if strings.TrimSpace(ir.SchemaRef) == "" || ir.SchemaRef != s.Ref() {
		return Record{}, mismatch(DetailDeclMismatch, "ir.schema_ref 应为 %q，实得 %q", s.Ref(), ir.SchemaRef)
	}
	names := make([]string, 0, len(ir.Slots))
	for name, val := range ir.Slots {
		def, ok := s.Slots[name]
		if !ok {
			return Record{}, forbidden(DetailSlotUnknown, "IR 出现未声明 slot %q", name)
		}
		if err := checkSlot(name, def, val); err != nil {
			return Record{}, err
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for name, def := range s.Slots {
		if !def.Required {
			continue
		}
		if _, ok := ir.Slots[name]; !ok {
			return Record{}, forbidden(DetailRequiredSlotAbsent, "IR 缺必需 slot %q", name)
		}
	}
	sum, err := jcs.Hash(ir)
	if err != nil {
		return Record{}, forbidden(DetailSchemaMalformed, "IR 无法规范化为摘要：%v", err)
	}
	rec := Record{
		TurnID: ir.TurnID, UserID: ir.UserID, SceneRef: ir.SceneRef, SchemaRef: ir.SchemaRef,
		ResultIRDigest: "sha256:" + hex.EncodeToString(sum[:]), Slots: names,
	}
	if p := protectedSlots(names, protected); len(p) > 0 {
		rec.ProtectedSlots = p
	}
	return rec, nil
}

// checkSlot 按 slot 类型校验取值；越界一律按"Hub 产出了不该由它产出的东西"拒。
func checkSlot(name string, def SlotDef, val any) error {
	switch name {
	case SlotText:
		if _, ok := val.(string); !ok {
			return forbidden(DetailSchemaMalformed, "slot %q 应为字符串", name)
		}
	case SlotStructured:
		if _, ok := val.(map[string]any); !ok {
			return forbidden(DetailSchemaMalformed, "slot %q 应为对象", name)
		}
		if err := scanNoAudio(name, val); err != nil {
			return err
		}
	case SlotMediaRef:
		list, ok := val.([]any)
		if !ok {
			return forbidden(DetailSchemaMalformed, "slot %q 应为数组", name)
		}
		for i, item := range list {
			txt, ok := item.(string)
			if !ok || !isBlobDigest(txt) {
				return redline(DetailMediaNotDigest,
					"slot %q 第 %d 项不是 blob 摘要：媒体字节不得进 IR（§5.4）", name, i)
			}
		}
	case SlotActions:
		list, ok := val.([]any)
		if !ok {
			return forbidden(DetailSchemaMalformed, "slot %q 应为数组", name)
		}
		allowed := def.Fields
		if len(allowed) == 0 {
			allowed = []string{"id", "method", "params_digest", "side_effect"}
		}
		for i, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				return forbidden(DetailSchemaMalformed, "slot %q 第 %d 项应为对象", name, i)
			}
			for k := range m {
				if !contains(allowed, k) {
					return redline(DetailActionField,
						"slot %q 第 %d 项出现未声明字段 %q：厂商私有指令不得进 IR（§5.4）", name, i, k)
				}
			}
			if err := scanNoAudio(name, item); err != nil {
				return err
			}
		}
	case SlotSpeakHint:
		if val == nil {
			return nil
		}
		m, ok := val.(map[string]any)
		if !ok {
			return forbidden(DetailSchemaMalformed, "slot %q 应为对象或 null", name)
		}
		// 先判"有没有音频字节"再判字段名：`audio_bytes` 这类键的结论应是越界合成，
		// 而不是"拼错字段名"，否则回退动作会走成改字段。
		if err := scanNoAudio(name, val); err != nil {
			return err
		}
		for k := range m {
			if len(def.Fields) > 0 && !contains(def.Fields, k) {
				return redline(DetailActionField, "slot %q 出现未声明字段 %q", name, k)
			}
		}
	}
	return nil
}

// audioKeyHints 是"疑似音频字节"的键名片段：IR 里出现它们即视为 Hub 越界合成。
var audioKeyHints = []string{"audio", "pcm", "wave", "sample", "bytes"}

func scanNoAudio(scope string, val any) error {
	switch v := val.(type) {
	case map[string]any:
		for k, sub := range v {
			lower := strings.ToLower(k)
			for _, hint := range audioKeyHints {
				if strings.Contains(lower, hint) {
					return redline(DetailAudioInBody,
						"slot %q 出现音频字节类字段 %q：Hub 不合成音频（§5.4）", scope, k)
				}
			}
			if err := scanNoAudio(scope, sub); err != nil {
				return err
			}
		}
	case []any:
		for _, sub := range v {
			if err := scanNoAudio(scope, sub); err != nil {
				return err
			}
		}
	}
	return nil
}

func isBlobDigest(s string) bool {
	const prefix = "sha256:"
	if !strings.HasPrefix(s, prefix) || len(s) != len(prefix)+64 {
		return false
	}
	for i := len(prefix); i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func protectedSlots(names, protected []string) []string {
	if len(protected) == 0 {
		return nil
	}
	out := make([]string, 0, len(protected))
	for _, p := range protected {
		for _, n := range names {
			if n == p {
				out = append(out, n)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}
