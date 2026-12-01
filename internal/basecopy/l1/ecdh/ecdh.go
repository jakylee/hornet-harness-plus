// Package ecdh 封装 P1.3 的 X25519 临时密钥交换。
//
// 口径：握手期双方各生成一次临时密钥，`hello.node_ephemeral` 与
// `challenge.hub_ephemeral` 交换公钥，共享密钥只进 HKDF，不直接用作密钥。
package ecdh

import (
	"crypto/ecdh"
	"crypto/rand"
	"errors"
)

// ErrBadPublicKey 表示对端公钥非法（长度不对或落在低阶点）。
var ErrBadPublicKey = errors.New("ecdh: 对端公钥非法")

// ErrLowOrderPoint 表示共享密钥全零（低阶点攻击特征）。
var ErrLowOrderPoint = errors.New("ecdh: 共享密钥为全零，拒绝使用")

// Pair 是一方的一次性密钥对。
type Pair struct {
	priv *ecdh.PrivateKey
}

// Generate 生成一对 X25519 临时密钥。
func Generate() (*Pair, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &Pair{priv: priv}, nil
}

// Public 返回 32 字节公钥。
func (p *Pair) Public() []byte {
	return p.priv.PublicKey().Bytes()
}

// Shared 与对端公钥协商共享密钥；全零共享密钥视为拒绝使用。
func (p *Pair) Shared(peer []byte) ([]byte, error) {
	pub, err := ecdh.X25519().NewPublicKey(peer)
	if err != nil {
		return nil, ErrBadPublicKey
	}
	ss, err := p.priv.ECDH(pub)
	if err != nil {
		return nil, ErrBadPublicKey
	}
	allZero := true
	for _, b := range ss {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return nil, ErrLowOrderPoint
	}
	return ss, nil
}
