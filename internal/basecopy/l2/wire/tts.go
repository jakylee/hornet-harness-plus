package wire

// tts.go 是 P14.3 的语音两路帧：`result_ir` / `blob` / `ack` / `act/result`（《权威方案》§5.5 逐字命名）。
//
// 结论前置：**两路共用同一套信封与签名，只换消息名**。给语音另开一种容器会让"帧是否合法"
// 出现两份判定，审计也就无从逐帧对账。
//
// 三条判定：
//
//  1. 下沉路（`result_ir`）只承载文本摘要与 `speak_hint`，**不含任何音频字节**；
//  2. 合成路（`blob`）每片自带序号/总数/摘要，`ack` 只回序号，逐片确认；
//  3. `act/result` 的 `executor` 如实标注合成发生地（`node` / `hub`），供计量归属使用。

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// 语音两路的消息名（§5.5）。
const (
	TypeResultIR  = "result_ir"
	TypeBlob      = "blob"
	TypeAck       = "ack"
	TypeActResult = "act/result"
)

var (
	// ErrTTSFrame 表示语音帧结构不合法。
	ErrTTSFrame = errors.New("wire: 语音帧不合法")
)

// ResultIRBody 组下沉帧：`{turn_id,user_id,scene_ref,slots,text_digest,text,speak_hint}`。
//
// `text` 与 `text_digest` 必须同源：端侧据此确认"合成的是同一段文本"。文本不是音频载体，
// 放进帧里不违反"音频字节不出端点"的判据。
func ResultIRBody(turnID, userID, sceneRef, text, textDigest string, slots []string, hint map[string]any) map[string]any {
	return ResultIRBodyWith(turnID, userID, sceneRef, text, textDigest, slots, hint, nil, nil)
}

// ResultIRBodyWith 是 T15（S28）的参数载体版本：额外带 `media_ref`（blob 摘要引用）与
// `actions`（动作引用 + 参数摘要）。
//
// 为什么用"加可选字段"而不是新帧类型：引用位属于同一个 `result_ir` 的既有语义
// （IR schema 早就有 `media_ref`/`actions` slot），新增帧类型会让旧端整类帧不认。
// 判据在 `ttsoffload`（引用必须是摘要、帧体量有上限），本函数只负责组帧。
func ResultIRBodyWith(turnID, userID, sceneRef, text, textDigest string, slots []string,
	hint map[string]any, mediaRef []string, actions []any) map[string]any {
	sl := make([]any, 0, len(slots))
	for _, s := range slots {
		sl = append(sl, s)
	}
	body := map[string]any{
		"turn_id": turnID, "user_id": userID, "scene_ref": sceneRef,
		"slots": sl, "text_digest": textDigest, "text": text,
	}
	if hint != nil {
		body["speak_hint"] = hint
	}
	if len(mediaRef) > 0 {
		refs := make([]any, 0, len(mediaRef))
		for _, r := range mediaRef {
			refs = append(refs, r)
		}
		body["media_ref"] = refs
	}
	if len(actions) > 0 {
		body["actions"] = actions
	}
	return body
}

// ParseMediaRef 取 `media_ref` 的字符串数组；非字符串元素跳过（类型不对不等于内容不对）。
func ParseMediaRef(body map[string]any) []string {
	out := []string{}
	if vs, ok := body["media_ref"].([]any); ok {
		for _, v := range vs {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

// ActResultBodyWithParams 是"播放回报 + 参数摘要"：端侧回 `params_digest` 让 Hub 断言
// "执行的是同一组参数"。
//
// 没有参数时不带这个字段：空摘要会被读成"参数已对齐"，那是假结论。
func ActResultBodyWithParams(turnID, outcome, executor, audioDigest, paramsDigest string) map[string]any {
	b := ActResultBody(turnID, outcome, executor, audioDigest)
	if paramsDigest != "" {
		b["params_digest"] = paramsDigest
	}
	return b
}

// BlobBody 组分片帧：音频片以 base64 传输，元数据带片摘要与整段摘要。
func BlobBody(turnID string, index, total, size int, digest, audioDigest, sceneRef string, payload []byte) map[string]any {
	return map[string]any{
		"turn_id": turnID, "index": index, "total": total, "bytes": size,
		"digest": digest, "audio_digest": audioDigest, "scene_ref": sceneRef,
		"audio_b64": base64.StdEncoding.EncodeToString(payload),
	}
}

// AckBody 组分片确认：只回序号，别的字段一概不带（多一个字段就是"确认之外的表态"）。
func AckChunkBody(index int) map[string]any { return map[string]any{"index": index} }

// ParseBlob 解分片帧并核对片摘要与声明体量。
func ParseBlob(body map[string]any) (index, total int, digest, audioDigest, sceneRef string, payload []byte, err error) {
	getInt := func(k string) (int, bool) {
		switch v := body[k].(type) {
		case float64:
			return int(v), true
		case int:
			return v, true
		case json.Number:
			n, e := v.Int64()
			return int(n), e == nil
		}
		return 0, false
	}
	index, ok := getInt("index")
	if !ok {
		return 0, 0, "", "", "", nil, fmt.Errorf("%w：缺 index", ErrTTSFrame)
	}
	total, ok = getInt("total")
	if !ok || total <= 0 {
		return 0, 0, "", "", "", nil, fmt.Errorf("%w：缺 total", ErrTTSFrame)
	}
	digest, _ = body["digest"].(string)
	audioDigest, _ = body["audio_digest"].(string)
	sceneRef, _ = body["scene_ref"].(string)
	raw, _ := body["audio_b64"].(string)
	if strings.TrimSpace(raw) == "" {
		return 0, 0, "", "", "", nil, fmt.Errorf("%w：缺 audio_b64", ErrTTSFrame)
	}
	payload, err = base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return 0, 0, "", "", "", nil, fmt.Errorf("%w：audio_b64 不可解", ErrTTSFrame)
	}
	sum := sha256.Sum256(payload)
	if got := "sha256:" + hex.EncodeToString(sum[:]); got != digest {
		return 0, 0, "", "", "", nil, fmt.Errorf("%w：片摘要不符（声明 %s 实得 %s）", ErrTTSFrame, digest, got)
	}
	if size, ok := getInt("bytes"); !ok || size != len(payload) {
		return 0, 0, "", "", "", nil, fmt.Errorf("%w：声明体量与片字节不符", ErrTTSFrame)
	}
	return index, total, digest, audioDigest, sceneRef, payload, nil
}

// ParseAck 解分片确认。
func ParseChunkAck(body map[string]any) (int, error) {
	switch v := body["index"].(type) {
	case float64:
		return int(v), nil
	case int:
		return v, nil
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("%w：index 不可解", ErrTTSFrame)
		}
		return int(n), nil
	}
	return 0, fmt.Errorf("%w：缺 index", ErrTTSFrame)
}

// ActResultBody 组播放回报：`{turn_id,outcome,executor,audio_digest?}`。
func ActResultBody(turnID, outcome, executor, audioDigest string) map[string]any {
	b := map[string]any{"turn_id": turnID, "outcome": outcome, "executor": executor}
	if audioDigest != "" {
		b["audio_digest"] = audioDigest
	}
	return b
}
