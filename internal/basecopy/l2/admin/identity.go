package admin

// identity.go 只做一件事：让 Hub 有一把可复用的 Ed25519 身份，并能把指纹打印给人看。
//
// 指纹口径逐字复用 `pintable.Fingerprint`（base64url(sha256(pub)[:10])），
// 客户端入网后比对的也是同一串——两处必须由同一实现派生，否则"指纹不一致"
// 会被误判为中间人。
//
// 保护强度：P13.1 以 0600 文件落盘（POSIX 真实 0600，Windows 仅只读属性）。
// 用 DPAPI 之类按用户加密属部署期硬化，随 P17 交付；本步在文档与注释里明写
// "不等于已受 OS 保护"，不许把"文件存在"当"密钥安全"。

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/pintable"
)

// ErrIdentityInvalid 对应启动期 `IDENTITY_INVALID`：身份材料缺失或不可解析，拒绝启动。
var ErrIdentityInvalid = errors.New("IDENTITY_INVALID")

// FileName 是 Hub 身份密钥文件名（`<keys>/hub.ed25519`）。
const FileName = "hub.ed25519"

// identityFile 是落盘格式：只存 32 字节 seed，不存公私钥对（可从 seed 复现）。
type identityFile struct {
	Version   int       `json:"version"`
	Alg       string    `json:"alg"`
	Seed      string    `json:"seed"`
	CreatedAt time.Time `json:"created_at"`
	Note      string    `json:"note,omitempty"`
}

// Identity 是已装载的 Hub 身份。
type Identity struct {
	Priv        ed25519.PrivateKey
	Pub         ed25519.PublicKey
	Fingerprint string
	Path        string
	// Created 为真表示本次是首启生成（日志与审计要区分"新建"与"复用"）。
	Created bool
}

// LoadOrCreate 读 `<dir>/hub.ed25519`；不存在则生成并落盘。
//
// 已存在但内容不可解析时**不重新生成**：把坏文件换掉等于悄悄丢失身份，
// 客户端 pin 表会全部失配，必须在启动期暴露给人处理。
func LoadOrCreate(dir string) (*Identity, error) {
	if dir == "" {
		return nil, fmt.Errorf("%w: 未给密钥目录", ErrIdentityInvalid)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("%w: 建密钥目录失败: %v", ErrIdentityInvalid, err)
	}
	path := filepath.Join(dir, FileName)

	raw, err := os.ReadFile(path)
	if err == nil {
		id, perr := parse(raw)
		if perr != nil {
			return nil, fmt.Errorf("%w: %s 已存在但不可用（不自动重建）: %v", ErrIdentityInvalid, path, perr)
		}
		id.Path = path
		return id, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: 读 %s 失败: %v", ErrIdentityInvalid, path, err)
	}

	id, gerr := generate()
	if gerr != nil {
		return nil, gerr
	}
	if werr := write(path, id.Priv); werr != nil {
		return nil, fmt.Errorf("%w: 落盘失败: %v", ErrIdentityInvalid, werr)
	}
	id.Path = path
	id.Created = true
	return id, nil
}

func generate() (*Identity, error) {
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, fmt.Errorf("%w: 生成 seed 失败: %v", ErrIdentityInvalid, err)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	return &Identity{Priv: priv, Pub: pub, Fingerprint: pintable.Fingerprint(pub)}, nil
}

func parse(raw []byte) (*Identity, error) {
	var f identityFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	if f.Version != 1 || f.Alg != "ed25519" {
		return nil, fmt.Errorf("version=%d alg=%q 不是本端格式", f.Version, f.Alg)
	}
	seed, err := base64.RawURLEncoding.DecodeString(f.Seed)
	if err != nil {
		return nil, fmt.Errorf("seed 解码失败: %v", err)
	}
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("seed 长度 %d，应 %d", len(seed), ed25519.SeedSize)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	return &Identity{Priv: priv, Pub: pub, Fingerprint: pintable.Fingerprint(pub)}, nil
}

func write(path string, priv ed25519.PrivateKey) error {
	f := identityFile{
		Version:   1,
		Alg:       "ed25519",
		Seed:      base64.RawURLEncoding.EncodeToString(priv.Seed()),
		CreatedAt: time.Now().UTC(),
		Note:      "seed 明文文件；OS 级加密随 P17 交付",
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return err
	}
	// Windows 上仅映射只读属性；POSIX 上为真实 0600。
	return os.Chmod(path, 0o600)
}
