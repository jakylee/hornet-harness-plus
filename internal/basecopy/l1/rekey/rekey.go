// Package rekey 实现 P1.3 的会话密钥代次管理与帧加解密接线。
//
// 口径（《权威方案》§14.1.1）：
//   - `kid=0` 由握手期派生；`rekey` 后 `kid` 严格 +1，跳号、回退、重放均判 `PROTO_REKEY_INVALID`；
//   - `nonce=seq‖kid‖sid_tag` 由 `framecodec.BuildNonce` 生成，`sid_tag` 跨代次保持稳定；
//   - 旧代次只保留一代用于在途帧解密，下一代建立后即丢弃。
package rekey

import (
	"errors"
	"fmt"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/kdf"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/framecodec"
)

// ErrRekeyInvalid 对应关键码 `PROTO_REKEY_INVALID`：代次不满足严格 +1。
var ErrRekeyInvalid = errors.New("rekey: 代次必须严格 +1（PROTO_REKEY_INVALID）")

// ErrNotReady 表示尚未完成 `kid=0` 派生。
var ErrNotReady = errors.New("rekey: 会话密钥尚未初始化")

// Dir 是帧方向。
type Dir int

const (
	// C2S 为客户端到宿主方向。
	C2S Dir = iota
	// S2C 为宿主到客户端方向。
	S2C
)

func (d Dir) String() string {
	if d == C2S {
		return "c2s"
	}
	return "s2c"
}

// Manager 管理一次会话的代次与密钥。
type Manager struct {
	transcript [32]byte
	sidTag     [4]byte
	cur        kdf.Keys
	prev       *kdf.Keys
	ready      bool
}

// New 创建管理器；`sidTag` 由会话握手期派生，跨代次稳定。
func New(transcript [32]byte, sidTag [4]byte) *Manager {
	return &Manager{transcript: transcript, sidTag: sidTag}
}

// Init 以 `kid=0` 派生首代密钥。
func (m *Manager) Init(shared []byte) (kdf.Keys, error) {
	k, err := kdf.Derive(m.transcript, shared, 0)
	if err != nil {
		return kdf.Keys{}, err
	}
	m.cur, m.prev, m.ready = k, nil, true
	return k, nil
}

// Rekey 以 `next` 派生新一代；`next` 必须等于当前 `kid+1`。
func (m *Manager) Rekey(shared []byte, next uint32) (kdf.Keys, error) {
	if !m.ready {
		return kdf.Keys{}, ErrNotReady
	}
	if next != m.cur.KID+1 {
		return kdf.Keys{}, fmt.Errorf("%w：当前 kid=%d，请求 kid=%d", ErrRekeyInvalid, m.cur.KID, next)
	}
	k, err := kdf.Derive(m.transcript, shared, next)
	if err != nil {
		return kdf.Keys{}, err
	}
	prev := m.cur
	m.prev, m.cur = &prev, k
	return k, nil
}

// KID 返回当前代次；未初始化时返回 0 且 ready=false。
func (m *Manager) KID() (uint32, bool) {
	return m.cur.KID, m.ready
}

// SidTag 返回会话标识，跨代次稳定。
func (m *Manager) SidTag() [4]byte { return m.sidTag }

// Current 返回当前代密钥。
func (m *Manager) Current() (kdf.Keys, bool) { return m.cur, m.ready }

// Previous 返回上一代密钥，用于在途帧解密。
func (m *Manager) Previous() (kdf.Keys, bool) {
	if m.prev == nil {
		return kdf.Keys{}, false
	}
	return *m.prev, true
}

func keyFor(k kdf.Keys, dir Dir) []byte {
	if dir == C2S {
		return k.C2S
	}
	return k.S2C
}

// AEAD 返回当前代的 AES-256-GCM 封装器。
func AEAD(k kdf.Keys, dir Dir) (*framecodec.AESGCMSealer, error) {
	return framecodec.NewAESGCMSealer(keyFor(k, dir))
}

// MAC 返回当前代的 HMAC-SHA256 封装器（标签截断在 framecodec 内处理）。
func MAC(k kdf.Keys, dir Dir) *framecodec.HMACSealer {
	return framecodec.NewHMACSealer(keyFor(k, dir))
}

// Seal 用当前代 AEAD 封装一帧，`nonce` 由 `seq‖kid‖sid_tag` 生成。
func (m *Manager) Seal(dir Dir, seq uint32, aad, plaintext []byte) ([]byte, []byte, error) {
	if !m.ready {
		return nil, nil, ErrNotReady
	}
	s, err := AEAD(m.cur, dir)
	if err != nil {
		return nil, nil, err
	}
	nonce := framecodec.BuildNonce(seq, m.cur.KID, m.sidTag)
	return s.Seal(nonce[:], aad, plaintext)
}

// Open 用当前代 AEAD 解封一帧。
func (m *Manager) Open(dir Dir, seq uint32, aad, ciphertext, tag []byte) ([]byte, error) {
	if !m.ready {
		return nil, ErrNotReady
	}
	s, err := AEAD(m.cur, dir)
	if err != nil {
		return nil, err
	}
	nonce := framecodec.BuildNonce(seq, m.cur.KID, m.sidTag)
	return s.Open(nonce[:], aad, ciphertext, tag)
}

// OpenPrev 用上一代密钥解封在途帧。
func (m *Manager) OpenPrev(dir Dir, seq uint32, kid uint32, aad, ciphertext, tag []byte) ([]byte, error) {
	if m.prev == nil {
		return nil, fmt.Errorf("%w：无上一代密钥", ErrRekeyInvalid)
	}
	if kid != m.prev.KID {
		return nil, fmt.Errorf("%w：上一代 kid=%d，请求 kid=%d", ErrRekeyInvalid, m.prev.KID, kid)
	}
	s, err := AEAD(*m.prev, dir)
	if err != nil {
		return nil, err
	}
	nonce := framecodec.BuildNonce(seq, kid, m.sidTag)
	return s.Open(nonce[:], aad, ciphertext, tag)
}
