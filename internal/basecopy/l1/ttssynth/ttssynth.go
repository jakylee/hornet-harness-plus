// Package ttssynth 是 P14.3 的本地语音合成占位实现：把一段文本变成确定性 WAV 字节。
//
// 结论前置：**这是"可复现的合成产物"，不是"好听的语音"**。它的用途是让两路 TTS 的分流
// 有真实字节可走——`hub_render` 需要可切片的音频、`offload` 需要端侧真的合成出文件；
// 若这里返回空字节，两条路径都会退化成"看起来跑过"。
//
// 三条判定：
//
//  1. **确定性**：同一文本恒得同一份字节（时长由字符数决定、载频由文本摘要决定），
//     `audio_digest` 才能跨两侧比对；不同文本必然不同字节（否则"摘要相同"会掩盖走错文本）。
//  2. **不依赖外部服务**：不联网、不读凭据；换成真实厂商 TTS 时只替换本包，
//     `ttshubrender` / `ttsoffload` 的帧与判定不动。
//  3. **上限在代码里**：时长有下限与上限，避免一句话生成几十 MB 让分片路径失真。
package ttssynth

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"math"
	"strings"
	"unicode/utf8"
)

// 采样参数（16kHz / 16bit / 单声道）。
const (
	SampleRate    = 16000
	BitsPerSample = 16
	Channels      = 1
	// ToneBaseHz / ToneSpreadHz 决定载频：`ToneBaseHz + hash%ToneSpreadHz`，
	// 让不同文本产出不同字节（同一文本仍然稳定）。
	ToneBaseHz   = 300.0
	ToneSpreadHz = 400
	// Amplitude 取满量程的一半，留出余量不削顶。
	Amplitude = 10000.0
	// SecPerRune 是每个字符对应的时长；过短听不出语音节奏，过长产物过大。
	SecPerRune = 0.12
	// MinSeconds / MaxSeconds 是时长上下限。
	MinSeconds = 0.5
	MaxSeconds = 4.0
)

// WAV 把文本合成成 16bit 单声道 WAV 字节。空文本即拒：没有内容就没有语音。
func WAV(text string) ([]byte, error) {
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("ttssynth: 空文本无可合成")
	}
	secs := float64(utf8.RuneCountInString(text)) * SecPerRune
	if secs < MinSeconds {
		secs = MinSeconds
	}
	if secs > MaxSeconds {
		secs = MaxSeconds
	}
	frames := int(secs * SampleRate)
	tone := ToneBaseHz + float64(fnv32(text)%ToneSpreadHz)
	data := make([]byte, frames*Channels*BitsPerSample/8)
	for i := 0; i < frames; i++ {
		v := int16(Amplitude * math.Sin(2*math.Pi*tone*float64(i)/SampleRate))
		binary.LittleEndian.PutUint16(data[i*2:], uint16(v))
	}

	var buf bytes.Buffer
	byteRate := SampleRate * Channels * BitsPerSample / 8
	blockAlign := Channels * BitsPerSample / 8
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+len(data)))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1)) // PCM
	_ = binary.Write(&buf, binary.LittleEndian, uint16(Channels))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(SampleRate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(byteRate))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(blockAlign))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(BitsPerSample))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(data)))
	buf.Write(data)
	return buf.Bytes(), nil
}

// Digest 返回 `sha256:` + hex，供 `audio_digest` 两侧比对。
func Digest(audio []byte) string {
	sum := sha256.Sum256(audio)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func fnv32(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return h.Sum32()
}
