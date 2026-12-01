// Package kdf 实现 P1.3 的 HKDF-SHA256 分标签派生（《权威方案》§14.1.1）。
//
// 口径：
//   - `ikm` 为 X25519 共享密钥；`salt=transcript_hash`（kid=0），
//     `salt=transcript_hash‖"hbs/8|rekey|"‖kid`（kid≥1）；
//   - 展开标签固定为 `hbs/8|frame|c2s`、`hbs/8|frame|s2c`、`hbs/8|frame|mac`；
//   - HKDF 按 RFC 5869 自实现（运行时依赖预算 ≤3，不引入 `x/crypto`）。
//
// `kid` 编码：按 owner 裁决（2026-11-23，`decisions.md#D-022`，定义处 §14.1.1 已补注），
// 拼进 salt 的 `kid` 取 4 字节大端（uint32 big-endian），随 P2.2 正例向量固化。
package kdf

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

// 展开标签（§14.1.1）。
const (
	LabelC2S   = "hbs/8|frame|c2s"
	LabelS2C   = "hbs/8|frame|s2c"
	LabelMAC   = "hbs/8|frame|mac"
	LabelRekey = "hbs/8|rekey|"
)

// KeyLen 是每条派生密钥的长度（AES-256 / HMAC-SHA256 均取 32 字节）。
const KeyLen = 32

// ErrOutputTooLong 表示 HKDF 展开长度超出 RFC 5869 上限。
var ErrOutputTooLong = errors.New("kdf: 展开长度超出上限")

// Keys 是一次会话（或一个 rekey 代）的三条密钥。
type Keys struct {
	KID uint32
	C2S []byte
	S2C []byte
	MAC []byte
}

// Extract 是 RFC 5869 的 HKDF-Extract；空 salt 等价于全零 salt。
func Extract(salt, ikm []byte) []byte {
	if len(salt) == 0 {
		salt = make([]byte, sha256.Size)
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write(ikm)
	return mac.Sum(nil)
}

// Expand 是 RFC 5869 的 HKDF-Expand。
func Expand(prk, info []byte, length int) ([]byte, error) {
	if length < 0 || length > 255*sha256.Size {
		return nil, ErrOutputTooLong
	}
	out := make([]byte, 0, length)
	var t []byte
	for i := 1; len(out) < length; i++ {
		mac := hmac.New(sha256.New, prk)
		mac.Write(t)
		mac.Write(info)
		mac.Write([]byte{byte(i)})
		t = mac.Sum(nil)
		out = append(out, t...)
	}
	return out[:length], nil
}

// Salt 计算某代派生所用的 salt。
func Salt(transcript [32]byte, kid uint32) []byte {
	if kid == 0 {
		s := make([]byte, len(transcript))
		copy(s, transcript[:])
		return s
	}
	s := make([]byte, 0, len(transcript)+len(LabelRekey)+4)
	s = append(s, transcript[:]...)
	s = append(s, []byte(LabelRekey)...)
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], kid)
	s = append(s, b[:]...)
	return s
}

// Derive 由共享密钥与 transcript 派生一代三条密钥。
func Derive(transcript [32]byte, shared []byte, kid uint32) (Keys, error) {
	if len(shared) == 0 {
		return Keys{}, fmt.Errorf("kdf: 共享密钥为空")
	}
	prk := Extract(Salt(transcript, kid), shared)
	keys := Keys{KID: kid}
	for _, item := range []struct {
		label string
		dst   *[]byte
	}{
		{LabelC2S, &keys.C2S},
		{LabelS2C, &keys.S2C},
		{LabelMAC, &keys.MAC},
	} {
		k, err := Expand(prk, []byte(item.label), KeyLen)
		if err != nil {
			return Keys{}, err
		}
		*item.dst = k
	}
	return keys, nil
}
