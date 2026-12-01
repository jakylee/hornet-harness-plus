package framecodec

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
)

// AESGCMSealer 是 flags.APP_ENCRYPTED=1 的认证方式：
// AES-256-GCM，tag 16 字节，nonce 由 BuildNonce 提供（§14.1.1）。
type AESGCMSealer struct {
	aead cipher.AEAD
}

// NewAESGCMSealer 以 32 字节密钥建立 AEAD。
func NewAESGCMSealer(key []byte) (*AESGCMSealer, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("framecodec: AES-256 需要 32 字节密钥，实际 %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &AESGCMSealer{aead: aead}, nil
}

// Seal 加密并产出 16 字节 tag。
func (s *AESGCMSealer) Seal(nonce, aad, plaintext []byte) ([]byte, []byte, error) {
	if len(nonce) != NonceLen {
		return nil, nil, fmt.Errorf("framecodec: nonce 长度必须为 %d", NonceLen)
	}
	out := s.aead.Seal(nil, nonce, plaintext, aad)
	ct := out[:len(plaintext)]
	tag := out[len(plaintext):]
	return append([]byte(nil), ct...), append([]byte(nil), tag...), nil
}

// Open 校验并解密。
func (s *AESGCMSealer) Open(nonce, aad, ciphertext, tag []byte) ([]byte, error) {
	if len(nonce) != NonceLen {
		return nil, fmt.Errorf("framecodec: nonce 长度必须为 %d", NonceLen)
	}
	joined := make([]byte, 0, len(ciphertext)+len(tag))
	joined = append(joined, ciphertext...)
	joined = append(joined, tag...)
	return s.aead.Open(nil, nonce, joined, aad)
}

// HMACSealer 是 flags.APP_ENCRYPTED=0 且 APP_SIGNED=1 的认证方式：
// 载荷明文传输，tag = HMAC-SHA256(k_mac, AAD‖payload) 截断 16 字节（§14.1.1）。
type HMACSealer struct {
	key []byte
}

// NewHMACSealer 以 k_mac 建立 MAC 认证器。
func NewHMACSealer(key []byte) *HMACSealer {
	return &HMACSealer{key: append([]byte(nil), key...)}
}

// Seal 计算 MAC；载荷不计密文。
func (s *HMACSealer) Seal(nonce, aad, plaintext []byte) ([]byte, []byte, error) {
	_ = nonce
	m := hmac.New(sha256.New, s.key)
	m.Write(aad)
	m.Write(plaintext)
	sum := m.Sum(nil)
	return append([]byte(nil), plaintext...), sum[:TagLen], nil
}

// Open 校验 MAC 后返回明文。
func (s *HMACSealer) Open(nonce, aad, ciphertext, tag []byte) ([]byte, error) {
	_ = nonce
	m := hmac.New(sha256.New, s.key)
	m.Write(aad)
	m.Write(ciphertext)
	want := m.Sum(nil)[:TagLen]
	if !hmac.Equal(want, tag) {
		return nil, ErrAuthFailed
	}
	return append([]byte(nil), ciphertext...), nil
}
