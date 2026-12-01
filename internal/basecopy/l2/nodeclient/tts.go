package nodeclient

// tts.go 是 P14.3 的端侧语音两路：收到 `result_ir` 就地合成并播放、收到 `blob` 逐片 ack
// 并在收齐后回报（《权威方案》§5.5 A/B 的 Node 侧动作）。
//
// 结论前置：**端侧只认摘要，不认"看起来像"**。下沉帧里的 `text_digest` 必须与帧内文本、
// 与刚收到的 `result` 正文一致；合成分片的片摘要与整段摘要都必须当场核对，错一片即拒。
//
// 四条判定：
//
//  1. 下沉路只接受 `slots=[text,speak_hint]` 的帧，且不得含音频载体（判据在 `ttsoffload`）；
//  2. 合成路每片 ack 一次；未收齐不回报 `played`；
//  3. 回报的 `executor` 如实：端侧合成写 `node`，Hub 合成写 `hub`；
//  4. 音频落地只在给了目录时发生（`-tts-dir`），默认不写盘——客户端不是音频仓库。

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/ttshubrender"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/ttsoffload"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/ttssynth"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

// ttsSceneCap 是场景声明语音能力的 caps 名；`ttsGrace` 是最后一条 `result` 之后
// 等语音帧的上限（决策 skip 时不会有任何帧，等到这个上限即正常结束）。
const (
	ttsSceneCap = "tts"
	ttsGrace    = 3 * time.Second
)

// hubAudio 是合成路的分片累积器。
//
// **生命周期是"每回合一段"，不是"每连接一段"**（T7/N4）：本结构在一条连接里只建一次，
// 若只在收齐时清空，某回合少一片就会把残片留给下一回合；下一回合若片数恰好与残留数相等，
// 会走进"集齐"分支并以 `audio_digest 不符` 报错——后果不是"此后不报完成"，而是**混片重装
// 把整条连接打断**。所以换回合（`turn_id` 变化）时先丢弃上一回合的全部残片。
type hubAudio struct {
	turnID      string
	total       int
	parts       map[int][]byte
	digests     map[int]string
	audioDigest string
	sceneRef    string
}

func newHubAudio() *hubAudio { return &hubAudio{parts: map[int][]byte{}, digests: map[int]string{}} }

// reset 丢弃上一回合的残片，只保留新的回合标识（T7）。
func (h *hubAudio) reset(turnID string) {
	h.turnID = turnID
	h.total = 0
	h.parts = map[int][]byte{}
	h.digests = map[int]string{}
	h.audioDigest = ""
	h.sceneRef = ""
}

// handleResultIR 处理下沉帧：核对摘要 → 本地合成 → 回 `act/result (executor=node)`。
func handleResultIR(body map[string]any, res *Result, ttsDir string) error {
	frame := ttsoffload.Frame{
		Type: wire.TypeResultIR, TurnID: bodyStr(body, "turn_id"),
		UserID: bodyStr(body, "user_id"), SceneRef: bodyStr(body, "scene_ref"),
		TextDigest: bodyStr(body, "text_digest"), Text: bodyStr(body, "text"),
	}
	if slots, ok := body["slots"].([]any); ok {
		for _, s := range slots {
			if v, ok := s.(string); ok {
				frame.Slots = append(frame.Slots, v)
			}
		}
	}
	if hint, ok := body["speak_hint"].(map[string]any); ok {
		frame.SpeakHint = hint
	}
	// T15：参数载体（只放引用）。端侧必须把它们**原样纳入帧复核**——把引用当自由文本
	// 直接忽略，等于让"Hub 声明了参数"与"端侧执行了参数"之间失去可核对的锚点。
	frame.MediaRef = wire.ParseMediaRef(body)
	if acts, ok := body["actions"].([]any); ok {
		for _, a := range acts {
			m, ok := a.(map[string]any)
			if !ok {
				return fmt.Errorf("%w：actions 项不是对象", ErrProtocol)
			}
			frame.Actions = append(frame.Actions, ttsoffload.ActionRef{
				ID:           bodyStr(m, "id"),
				Method:       bodyStr(m, "method"),
				ParamsDigest: bodyStr(m, "params_digest"),
				SideEffect:   bodyStr(m, "side_effect"),
				ApprovalRef:  bodyStr(m, "approval_ref"),
			})
		}
	}
	if err := ttsoffload.Verify(frame); err != nil {
		return fmt.Errorf("%w：下沉帧不合规：%v", ErrProtocol, err)
	}
	// 与刚收到的 `result` 对齐：合成对象必须是用户看到的那段话。
	if frame.TurnID != res.TurnID {
		return fmt.Errorf("%w：下沉帧 turn_id %s 与当前回合 %s 不符", ErrProtocol, frame.TurnID, res.TurnID)
	}
	if frame.Text != res.Reply {
		return fmt.Errorf("%w：下沉帧文本与 result 正文不一致", ErrProtocol)
	}

	audio, err := ttssynth.WAV(frame.Text)
	if err != nil {
		return fmt.Errorf("端侧合成失败：%w", err)
	}
	if ttsDir != "" {
		if err := writeAudio(ttsDir, "node-"+frame.TurnID+".wav", audio); err != nil {
			return err
		}
	}
	res.TTSOffloads++
	res.TTSLastAudio = ttssynth.Digest(audio)
	// T15：把"实际收到的引用位"与参数摘要留在结果里。
	res.FrameSlots = append([]string(nil), frame.Slots...)
	res.MediaRefs = append([]string(nil), frame.MediaRef...)
	if dg, derr := frame.ParamsDigest(); derr == nil {
		res.ParamsDigest = dg
	}
	return nil
}

// handleBlob 处理一片合成音频：核对 → ack → 收齐即回报。
func (h *hubAudio) handleBlob(body map[string]any, res *Result, ttsDir string,
	dropAcks bool, send func(typ string, body map[string]any) error) (bool, error) {
	index, total, digest, audioDgst, sceneRef, payload, err := wire.ParseBlob(body)
	if err != nil {
		return false, fmt.Errorf("%w：分片不合规：%v", ErrProtocol, err)
	}
	// 越界分片就地拒绝，且**不改动累积器**：写过界索引会让"集齐"分支假命中，
	// 再以"缺第 i 片"报错，与真正的缺片混在同一处日志里。
	if index < 0 || index >= total {
		return false, fmt.Errorf("%w：分片索引越界：index=%d total=%d", ErrProtocol, index, total)
	}
	turnID := bodyStr(body, "turn_id")
	// T7：回合变了就先丢上一回合的残片。判据是 `turn_id` 变化而不是"收齐"，因为
	// 恰恰是"没机会收齐"的那次回合需要被清掉。
	if turnID != h.turnID {
		h.reset(turnID)
	}
	h.total = total
	h.audioDigest = audioDgst
	h.sceneRef = sceneRef
	if h.parts == nil {
		h.parts = map[int][]byte{}
	}
	if h.digests == nil {
		h.digests = map[int]string{}
	}
	h.parts[index] = payload
	h.digests[index] = digest
	if dropAcks {
		// 演练失败面：收下但不确认、也不判完成，让 Hub 侧的"缺片"判定真的被触发。
		return false, nil
	}
	if err := send(wire.TypeAck, wire.AckChunkBody(index)); err != nil {
		return false, fmt.Errorf("%w：回 ack 失败：%w", ErrStreamBroken, err)
	}
	if len(h.parts) != h.total {
		return false, nil
	}
	joined := make([]byte, 0, h.total*len(payload))
	for i := 0; i < h.total; i++ {
		part, ok := h.parts[i]
		if !ok {
			return false, fmt.Errorf("%w：缺第 %d 片却已集齐：分片索引不连续", ErrProtocol, i)
		}
		joined = append(joined, part...)
	}
	if ttssynth.Digest(joined) != h.audioDigest {
		return false, fmt.Errorf("%w：重装后 audio_digest 不符", ErrProtocol)
	}
	// 本地复核分片表：片量、序号、摘要都按 `ttshubrender` 同一套判定。
	chunks := make([]ttshubrender.Chunk, 0, h.total)
	payloads := make([][]byte, 0, h.total)
	for i := 0; i < h.total; i++ {
		payloads = append(payloads, h.parts[i])
		chunks = append(chunks, ttshubrender.Chunk{
			Index: i, Total: h.total, Bytes: len(h.parts[i]), Digest: h.digests[i],
			SceneRef: h.sceneRef, AudioDgst: h.audioDigest,
		})
	}
	if err := ttshubrender.VerifyChunks(chunks, payloads); err != nil {
		return false, fmt.Errorf("%w：本地分片复核失败：%v", ErrProtocol, err)
	}
	if ttsDir != "" {
		if err := writeAudio(ttsDir, "hub-"+h.turnID+".wav", joined); err != nil {
			return false, err
		}
	}
	res.TTSRenders++
	res.TTSLastAudio = h.audioDigest
	h.parts = map[int][]byte{}
	h.digests = map[int]string{}
	return true, nil
}

func writeAudio(dir, name string, audio []byte) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("建音频目录失败：%w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), audio, 0o644); err != nil {
		return fmt.Errorf("音频落盘失败：%w", err)
	}
	return nil
}

func bodyStr(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func containsStr(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// wantsClass 判本次运行是否要回报该产物类（D-151）。
//
// 未在清单里的类一律不发：端侧没做这件事却发"做完了"，是往事实链里写假事实。
func wantsClass(classes []string, class string) bool {
	for _, c := range classes {
		if c == class {
			return true
		}
	}
	return false
}
