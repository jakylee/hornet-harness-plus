// Package framecodec 实现 `hbs/8` 帧的二进制编解码（《权威方案》§14.1）。
//
// 布局（固定）：
//
//	MAGIC "HBS1"(4)│ver(1)│kind(1)│flags(1)│chan(1)
//	│seq(4)│sid_tag(4)│payload_len(4)│nonce(12)│ciphertext│tag(16)
//
// AAD = MAGIC..payload_len（即前 20 字节，不含 nonce）。
//
// 口径边界：`flags` 的位序、`kind` 的枚举值在《权威方案》§14.1 尚未逐位写死，
// 本包按"位掩码原样透传"实现，只给出名字常量，不赋予额外语义；冻结时如与
// 定义处不一致，须按过程纪律 L2 流程对齐，不得由本包单方面改口径。
package framecodec

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	// Magic 是帧魔数。
	Magic = "HBS1"
	// Version 是 `hbs/8` 的版本字节。
	Version uint8 = 1
	// NonceLen 是 nonce 字段长度。
	NonceLen = 12
	// TagLen 是 tag 字段长度。
	TagLen = 16
	// HeaderLen 是头部总长度（含 nonce）。
	HeaderLen = 4 + 1 + 1 + 1 + 1 + 4 + 4 + 4 + NonceLen
	// AADLen 是参与认证的头部长度（MAGIC..payload_len）。
	AADLen = 4 + 1 + 1 + 1 + 1 + 4 + 4 + 4
	// MaxPayload 是帧载荷上限（§14.3：帧上限 1MB，握手协商）。
	MaxPayload = 1 << 20
)

// flags 位名（§14.1 列举的七种）。位序待定义处固化。
const (
	FlagAppSigned    uint8 = 1 << 0
	FlagAppEncrypted uint8 = 1 << 1
	FlagCompressed   uint8 = 1 << 2
	FlagLast         uint8 = 1 << 3
	FlagContract     uint8 = 1 << 4
	FlagMetered      uint8 = 1 << 5
	FlagCoalesced    uint8 = 1 << 6
)

var (
	// ErrMagic 表示魔数不符。
	ErrMagic = errors.New("framecodec: 魔数不符")
	// ErrVersion 表示版本字节不是 hbs/8。
	ErrVersion = errors.New("framecodec: 版本不符")
	// ErrTooShort 表示帧长度不足以容纳头部。
	ErrTooShort = errors.New("framecodec: 帧短于头部长度")
	// ErrPayloadLen 表示声明长度与实际字节数不一致。
	ErrPayloadLen = errors.New("framecodec: payload_len 与实际不符")
	// ErrPayloadTooLarge 表示载荷超过上限。
	ErrPayloadTooLarge = errors.New("framecodec: 载荷超过 1MB 上限")
	// ErrNoSealer 表示需要认证但未提供 Sealer。
	ErrNoSealer = errors.New("framecodec: 缺少 Sealer")
	// ErrAuthFailed 表示认证失败。
	ErrAuthFailed = errors.New("framecodec: 认证失败")
	// ErrUnexpectedAuth 表示未置认证位却带了 tag。
	ErrUnexpectedAuth = errors.New("framecodec: 未置认证位却带 tag")
)

// Header 是帧头字段（不含密文与 tag）。
type Header struct {
	Ver        uint8
	Kind       uint8
	Flags      uint8
	Chan       uint8
	Seq        uint32
	SidTag     [4]byte
	PayloadLen uint32
	Nonce      [NonceLen]byte
}

// Frame 是解码后的帧：Payload 为明文，Tag 为认证标签。
type Frame struct {
	Header
	Payload []byte
	Tag     [TagLen]byte
}

// Sealer 抽象两种认证方式：AEAD（AES-256-GCM）与 MAC（HMAC-SHA256 截断）。
type Sealer interface {
	Seal(nonce, aad, plaintext []byte) (ciphertext []byte, tag []byte, err error)
	Open(nonce, aad, ciphertext, tag []byte) ([]byte, error)
}

// BuildNonce 按 §14.1.1 组装 nonce = seq(4)‖kid(4)‖sid_tag(4)。
func BuildNonce(seq, kid uint32, sidTag [4]byte) [NonceLen]byte {
	var n [NonceLen]byte
	binary.BigEndian.PutUint32(n[0:4], seq)
	binary.BigEndian.PutUint32(n[4:8], kid)
	copy(n[8:12], sidTag[:])
	return n
}

// Encode 把帧编码为字节。认证方式由 flags 决定：
// 置 APP_ENCRYPTED 走 AEAD，仅置 APP_SIGNED 走 MAC，两者都不置为明文帧。
func Encode(f Frame, s Sealer) ([]byte, error) {
	if len(f.Payload) > MaxPayload {
		return nil, fmt.Errorf("%w: %d", ErrPayloadTooLarge, len(f.Payload))
	}
	h := f.Header
	h.Ver = Version
	h.PayloadLen = uint32(len(f.Payload))

	auth := h.Flags&(FlagAppEncrypted|FlagAppSigned) != 0
	if auth && s == nil {
		return nil, ErrNoSealer
	}

	body := f.Payload
	var tag [TagLen]byte
	if auth {
		if len(h.Nonce) == 0 {
			return nil, fmt.Errorf("framecodec: 认证帧必须带 nonce")
		}
		ct, tg, err := s.Seal(h.Nonce[:], aadBytes(h), f.Payload)
		if err != nil {
			return nil, err
		}
		body = ct
		copy(tag[:], tg)
		h.PayloadLen = uint32(len(ct))
	}

	out := make([]byte, HeaderLen+len(body)+TagLen)
	out[0], out[1], out[2], out[3] = 'H', 'B', 'S', '1'
	out[4] = h.Ver
	out[5] = h.Kind
	out[6] = h.Flags
	out[7] = h.Chan
	binary.BigEndian.PutUint32(out[8:12], h.Seq)
	copy(out[12:16], h.SidTag[:])
	binary.BigEndian.PutUint32(out[16:20], h.PayloadLen)
	copy(out[20:32], h.Nonce[:])
	copy(out[HeaderLen:], body)
	copy(out[HeaderLen+len(body):], tag[:])
	return out, nil
}

// Decode 解析帧字节并验证认证标签。
func Decode(b []byte, s Sealer) (Frame, error) {
	if len(b) < HeaderLen+TagLen {
		return Frame{}, ErrTooShort
	}
	if string(b[0:4]) != Magic {
		return Frame{}, ErrMagic
	}
	if b[4] != Version {
		return Frame{}, fmt.Errorf("%w: %d", ErrVersion, b[4])
	}
	h := Header{
		Ver:   b[4],
		Kind:  b[5],
		Flags: b[6],
		Chan:  b[7],
		Seq:   binary.BigEndian.Uint32(b[8:12]),
	}
	copy(h.SidTag[:], b[12:16])
	h.PayloadLen = binary.BigEndian.Uint32(b[16:20])
	if h.PayloadLen > MaxPayload {
		return Frame{}, fmt.Errorf("%w: %d", ErrPayloadTooLarge, h.PayloadLen)
	}
	copy(h.Nonce[:], b[20:32])

	bodyLen := int(h.PayloadLen)
	if len(b) != HeaderLen+bodyLen+TagLen {
		return Frame{}, fmt.Errorf("%w: 声明 %d, 实际帧 %d", ErrPayloadLen, bodyLen, len(b)-HeaderLen-TagLen)
	}
	body := b[HeaderLen : HeaderLen+bodyLen]
	var tag [TagLen]byte
	copy(tag[:], b[HeaderLen+bodyLen:])

	auth := h.Flags&(FlagAppEncrypted|FlagAppSigned) != 0
	if !auth {
		// 明文帧：tag 必须全零
		var zero [TagLen]byte
		if tag != zero {
			return Frame{}, ErrUnexpectedAuth
		}
		return Frame{Header: h, Payload: append([]byte(nil), body...)}, nil
	}
	if s == nil {
		return Frame{}, ErrNoSealer
	}
	pt, err := s.Open(h.Nonce[:], aadBytes(h), body, tag[:])
	if err != nil {
		return Frame{}, fmt.Errorf("%w: %v", ErrAuthFailed, err)
	}
	return Frame{Header: h, Payload: pt, Tag: tag}, nil
}

// aadBytes 构造 AAD：MAGIC..payload_len（20 字节）。
func aadBytes(h Header) []byte {
	out := make([]byte, AADLen)
	out[0], out[1], out[2], out[3] = 'H', 'B', 'S', '1'
	out[4] = h.Ver
	out[5] = h.Kind
	out[6] = h.Flags
	out[7] = h.Chan
	binary.BigEndian.PutUint32(out[8:12], h.Seq)
	copy(out[12:16], h.SidTag[:])
	binary.BigEndian.PutUint32(out[16:20], h.PayloadLen)
	return out
}
