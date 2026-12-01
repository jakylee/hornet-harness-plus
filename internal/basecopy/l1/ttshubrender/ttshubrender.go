// Package ttshubrender 实现 P11.3 动作②后半：Node 无 `speak_tts` 时的 Hub 侧合成与 blob 下发
// （《权威方案》§5.5 B 路径、§14.2/§14.4 分片与确认）。
//
// 结论前置：**Hub 合成是"兜底"，不是"默认"**。它把 Hub CPU/内存与 N 帧往返都押上，因此
// 每一片都必须被逐片确认；丢一片就当整条下发失败，不允许"播了大部分"当作完成。
//
// 四条判定：
//
//  1. **分片上限单点在 `contractorch.MaxBlobChunk`**（§14.2：分片 256KB + 摘要）：本包不另设阈值。
//  2. **逐片摘要**：每片给 `sha256(片字节)`，重装前逐片核对，错序/丢片/改字节都拒。
//  3. **逐片 ack**：ack 必须覆盖 0..N-1 且每片恰好一次；缺片即 `BLOB_CHUNK_UNACKED`。
//  4. **结果标注 `executor:"hub"`**：合成发生在 Hub，`act/result` 必须如实这么写（§5.8 计量归属）。
//
// 边界：本包不做实际音频合成（合成由 Hub 侧渲染插件完成），只判"下发是否完整、
// 归属是否如实"；字节不出 Node 的反向约束在 `ttsoffload`。
package ttshubrender

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/contractorch"
)

// 结论码：沿用 §14.3 已登记码。
const (
	CodeSchemaIncompatible = "SCHEMA_INCOMPATIBLE"
	CodeProtoBadRequest    = "PROTO_BAD_REQUEST"
	CodeOffloadRedline     = "OFFLOAD_REDLINE_VIOLATION"
)

// 归类码（detail，不进 `hbs/8`）。
const (
	DetailAudioMissing   = "TTS_HUB_RENDER_AUDIO_MISSING"
	DetailChunkMalformed = "TTS_HUB_RENDER_CHUNK_MALFORMED"
	DetailChunkDigest    = "TTS_HUB_RENDER_CHUNK_DIGEST_MISMATCH"
	DetailChunkUnacked   = "TTS_HUB_RENDER_CHUNK_UNACKED"
	DetailAckUnknown     = "TTS_HUB_RENDER_ACK_UNKNOWN"
	DetailAckDuplicate   = "TTS_HUB_RENDER_ACK_DUPLICATE"
	DetailResultInvalid  = "TTS_HUB_RENDER_RESULT_INVALID"
)

// ChunkSize 直接取分片单点（不在本包复制 256KB 这个数）。
const ChunkSize = contractorch.MaxBlobChunk

// FrameTypeBlob 是分片帧的类型名（§5.5 B：`blob {audio chunk × N, audio_digest, scene_ref}`）。
const FrameTypeBlob = "blob"

// ExecutorHub 是 Hub 合成路径的归属标注（§5.8）。
const ExecutorHub = "hub"

// Error 是 Hub 合成路径的拒绝形态。
type Error struct {
	Code   string
	Detail string
	Msg    string
}

func (e *Error) Error() string { return fmt.Sprintf("%s(%s): %s", e.Code, e.Detail, e.Msg) }

func invalid(detail, format string, args ...any) error {
	return &Error{Code: CodeSchemaIncompatible, Detail: detail, Msg: fmt.Sprintf(format, args...)}
}

func badRequest(detail, format string, args ...any) error {
	return &Error{Code: CodeProtoBadRequest, Detail: detail, Msg: fmt.Sprintf(format, args...)}
}

// Chunk 是一片下发的元数据（片序号从 0 起，`Total` 为总片数）。
type Chunk struct {
	Index     int    `json:"index"`
	Total     int    `json:"total"`
	Bytes     int    `json:"bytes"`
	Digest    string `json:"digest"`
	SceneRef  string `json:"scene_ref"`
	AudioDgst string `json:"audio_digest"`
}

// Split 把音频字节切成 ≤ `ChunkSize` 的分片，并给出整段摘要。
// 空音频即拒：没有音频就没有"Hub 合成"这回事，调用方应回退纯文本（§5.4 必需列）。
func Split(audio []byte, sceneRef string) ([]Chunk, error) {
	if len(audio) == 0 {
		return nil, invalid(DetailAudioMissing, "Hub 合成路径无音频字节：应回退纯文本显示")
	}
	if strings.TrimSpace(sceneRef) == "" {
		return nil, invalid(DetailChunkMalformed, "分片缺 scene_ref")
	}
	audioSum := sha256.Sum256(audio)
	audioDgst := "sha256:" + hex.EncodeToString(audioSum[:])
	total := (len(audio) + ChunkSize - 1) / ChunkSize
	out := make([]Chunk, 0, total)
	for i := 0; i < total; i++ {
		lo := i * ChunkSize
		hi := lo + ChunkSize
		if hi > len(audio) {
			hi = len(audio)
		}
		part := audio[lo:hi]
		sum := sha256.Sum256(part)
		out = append(out, Chunk{
			Index: i, Total: total, Bytes: len(part),
			Digest:    "sha256:" + hex.EncodeToString(sum[:]),
			SceneRef:  sceneRef,
			AudioDgst: audioDgst,
		})
	}
	return out, nil
}

// Ack 是 Node 的分片确认（§5.5 B：`ack × N`）。
type Ack struct {
	Index int `json:"index"`
}

// EnsureAcked 校验"每片恰好确认一次"：缺片、重复、越界都拒。
// 只有全部确认后，调用方才允许把这条下发记为完成。
func EnsureAcked(chunks []Chunk, acks []Ack) error {
	if len(chunks) == 0 {
		return invalid(DetailChunkMalformed, "无分片：Hub 合成路径必须有分片")
	}
	seen := map[int]int{}
	for _, a := range acks {
		if a.Index < 0 || a.Index >= len(chunks) {
			return badRequest(DetailAckUnknown, "ack 片号 %d 越界（共 %d 片）", a.Index, len(chunks))
		}
		seen[a.Index]++
		if seen[a.Index] > 1 {
			return badRequest(DetailAckDuplicate, "第 %d 片被重复确认", a.Index)
		}
	}
	for i := range chunks {
		if seen[i] == 0 {
			return badRequest(DetailChunkUnacked, "第 %d 片未被确认：丢一片即整条下发失败", i)
		}
	}
	return nil
}

// VerifyChunks 复核分片列表自洽：序号连续、总数一致、每片不超上限、摘要形态合法。
// `payloads` 为实际片字节（按序）；为空时只做元数据核对。
func VerifyChunks(chunks []Chunk, payloads [][]byte) error {
	if len(chunks) == 0 {
		return invalid(DetailChunkMalformed, "无分片")
	}
	for i, c := range chunks {
		if c.Index != i || c.Total != len(chunks) {
			return invalid(DetailChunkMalformed, "第 %d 片序号/总数不符（index=%d total=%d）", i, c.Index, c.Total)
		}
		if c.Bytes > ChunkSize || c.Bytes <= 0 {
			return invalid(DetailChunkMalformed, "第 %d 片体量 %d 不在 (0,%d] 内", i, c.Bytes, ChunkSize)
		}
		if !isDigest(c.Digest) || !isDigest(c.AudioDgst) {
			return invalid(DetailChunkMalformed, "第 %d 片摘要形态不符", i)
		}
		if len(payloads) > i {
			sum := sha256.Sum256(payloads[i])
			if got := "sha256:" + hex.EncodeToString(sum[:]); got != c.Digest {
				return invalid(DetailChunkDigest, "第 %d 片字节摘要不符：声明 %s 实得 %s", i, c.Digest, got)
			}
			if len(payloads[i]) != c.Bytes {
				return invalid(DetailChunkMalformed, "第 %d 片声明体量 %d 与实际 %d 不符", i, c.Bytes, len(payloads[i]))
			}
		}
	}
	return nil
}

// Result 是 Hub 合成路径的 `act/result`（§5.5 B：`outcome:"played", executor:"hub"`）。
type Result struct {
	Type      string `json:"type"`
	TurnID    string `json:"turn_id"`
	Outcome   string `json:"outcome"`
	Executor  string `json:"executor"`
	AudioDgst string `json:"audio_digest"`
}

// VerifyResult 只接受"播放完成 + Hub 执行"：合成发生在 Hub，标注成 node 会污染计量归属（§5.8）。
func VerifyResult(r Result) error {
	if r.Type != "act/result" || strings.TrimSpace(r.TurnID) == "" {
		return invalid(DetailResultInvalid, "回报 type/turn_id 不合法：%+v", r)
	}
	if r.Outcome != "played" {
		return invalid(DetailResultInvalid, "outcome 应为 played，实得 %q", r.Outcome)
	}
	if r.Executor != ExecutorHub {
		return invalid(DetailResultInvalid, "executor 应为 %q（合成在 Hub），实得 %q", ExecutorHub, r.Executor)
	}
	if !isDigest(r.AudioDgst) {
		return invalid(DetailResultInvalid, "audio_digest 形态不符：%q", r.AudioDgst)
	}
	return nil
}

func isDigest(s string) bool {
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
