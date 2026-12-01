// Package deviceid 实现设备身份与 `node_id` 派生（《权威方案》§10.1、§6.2）。
//
// 口径：
//   - 设备身份为 Ed25519 密钥对，首启生成；`node_id = base32(sha256(pubkey)[0:10])`。
//   - 存储形态为 32 字节 seed（`ed25519.NewKeyFromSeed` 可重建私钥），公钥由 seed 派生，
//     不单独存储——避免公钥与私钥不配对。
//   - 设备身份只承担传输与执行，不构成用户身份自证（I-USER）。
//
// base32 编码取 RFC 4648 标准字母表、无填充、大写：10 字节 = 80 bit = 16 字符。
// 定义处只写 `base32(...)` 未规定填充与大小写，本包的选择为 P1.1 骨架口径，
// `hbs/8` 冻结前须在定义处固化，不得由本包单方面改口径。
package deviceid

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
)

const (
	// SeedLen 是 seed 字节长度。
	SeedLen = 32
	// NodeIDBytes 是参与 base32 的摘要前缀字节数（定义处为 §10.1）。
	NodeIDBytes = 10
)

var (
	// ErrBadSeed 表示 seed 长度非法。
	ErrBadSeed = errors.New("deviceid: seed 长度非法")
	// ErrNilIdentity 表示身份为空。
	ErrNilIdentity = errors.New("deviceid: 身份为空")
)

// Identity 是设备身份：seed 为私钥材料，Pub 为派生公钥，NodeID 为公开标识。
type Identity struct {
	Seed   []byte
	Pub    ed25519.PublicKey
	Priv   ed25519.PrivateKey
	NodeID string
}

// NodeID 按定义处口径派生：base32(sha256(pub)[0:10])。
func NodeID(pub []byte) string {
	sum := sha256.Sum256(pub)
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:NodeIDBytes])
}

// Generate 生成新设备身份。
func Generate() (Identity, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Identity{}, fmt.Errorf("deviceid: 密钥生成失败: %w", err)
	}
	seed, err := seedOf(priv)
	if err != nil {
		return Identity{}, err
	}
	return Identity{Seed: seed, Pub: pub, Priv: priv, NodeID: NodeID(pub)}, nil
}

// FromSeed 从 seed 重建身份，用于首启后的每次启动。
func FromSeed(seed []byte) (Identity, error) {
	if len(seed) != SeedLen {
		return Identity{}, fmt.Errorf("%w: 期望 %d 字节，实际 %d", ErrBadSeed, SeedLen, len(seed))
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok {
		return Identity{}, ErrNilIdentity
	}
	return Identity{Seed: append([]byte(nil), seed...), Pub: pub, Priv: priv, NodeID: NodeID(pub)}, nil
}

// VerifyNodeID 校验外部声明的 node_id 是否与该公钥匹配。
func VerifyNodeID(pub []byte, want string) error {
	if NodeID(pub) != want {
		return fmt.Errorf("deviceid: node_id 与公钥不符: 声明 %q", want)
	}
	return nil
}

func seedOf(priv ed25519.PrivateKey) ([]byte, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, ErrNilIdentity
	}
	return append([]byte(nil), priv.Seed()...), nil
}
