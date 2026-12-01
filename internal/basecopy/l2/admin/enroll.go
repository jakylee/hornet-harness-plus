package admin

// enroll.go 是"入网"这一侧的全部事实：设备注册表 + 客户端持有的 bundle。
//
// 为什么不复用 `pintable`：pin 表记的是 **hub 公钥**（客户端防中间人），这里记的是
// **设备公钥**（服务端认设备）。两者方向相反，键与用途都不同，合并会让
// "谁 pin 谁"在代码里消失。
//
// 落点：
//   - `<keys>/devices/<node_id>.json`：服务端注册表，一台设备一份；
//   - `<out>`（`hornetctl node enroll --out`）：客户端 bundle，含设备 seed、hub 公钥
//     与指纹。**bundle 就是设备私钥**，权限 0600，禁止提交、禁止贴日志。
//
// `status` 只有 `active` / `revoked` 两个取值：撤销不删文件，留着才能回答
// "这台设备什么时候被谁撤的"。

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/deviceid"
)

const (
	// DeviceStatusActive / DeviceStatusRevoked 是注册表仅有的两个状态。
	DeviceStatusActive  = "active"
	DeviceStatusRevoked = "revoked"
	// DevicesDirName 是注册表目录名（相对 `<keys>`）。
	DevicesDirName = "devices"
	// BundleVersion 是客户端 bundle 的格式版本。
	BundleVersion = 1
)

var ErrDeviceNotEnrolled = errors.New("wire: 设备未登记")
var ErrDeviceRevoked = errors.New("wire: 设备已撤销")
var ErrDevicePubMismatch = errors.New("wire: 设备公钥与登记不符")
var ErrRegistryInvalid = errors.New("IDENTITY_INVALID: 设备注册表不可解析")

// Device 是注册表里的一台设备。
type Device struct {
	Version    int        `json:"version"`
	NodeID     string     `json:"node_id"`
	NodePub    string     `json:"node_pub"`
	Name       string     `json:"name"`
	EnrolledAt time.Time  `json:"enrolled_at"`
	Status     string     `json:"status"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	HubFP      string     `json:"hub_fp"`
}

// Registry 是设备注册表（一个目录）。
type Registry struct {
	dir string
}

// OpenRegistry 打开（必要时创建）`<keysDir>/devices`。
func OpenRegistry(keysDir string) (*Registry, error) {
	if strings.TrimSpace(keysDir) == "" {
		return nil, fmt.Errorf("%w: 未给密钥目录", ErrRegistryInvalid)
	}
	dir := filepath.Join(keysDir, DevicesDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("%w: 建目录失败: %v", ErrRegistryInvalid, err)
	}
	return &Registry{dir: dir}, nil
}

// Dir 返回注册表目录（日志用）。
func (r *Registry) Dir() string { return r.dir }

func (r *Registry) path(nodeID string) string {
	return filepath.Join(r.dir, nodeID+".json")
}

// Lookup 按 `node_id` 查设备。不存在返回 (零值, false, nil)——"没登记"是正常结论，
// 不是错误；文件坏掉才是错误（坏文件不当作未登记，否则删坏文件就能绕过撤销）。
func (r *Registry) Lookup(nodeID string) (Device, bool, error) {
	raw, err := os.ReadFile(r.path(nodeID))
	if errors.Is(err, os.ErrNotExist) {
		return Device{}, false, nil
	}
	if err != nil {
		return Device{}, false, fmt.Errorf("%w: 读 %s 失败: %v", ErrRegistryInvalid, nodeID, err)
	}
	var d Device
	if err := json.Unmarshal(raw, &d); err != nil {
		return Device{}, false, fmt.Errorf("%w: %s 不是合法 JSON: %v", ErrRegistryInvalid, nodeID, err)
	}
	if d.NodeID == "" || d.NodePub == "" {
		return Device{}, false, fmt.Errorf("%w: %s 缺 node_id/node_pub", ErrRegistryInvalid, nodeID)
	}
	return d, true, nil
}

// Add 写一台新设备。已存在同名 `node_id` 即拒绝——重登记会覆盖撤销状态，
// 等于给"撤了再登记"留后门，必须显式走 `node revoke` + 新人网。
func (r *Registry) Add(d Device) error {
	if d.NodeID == "" || d.NodePub == "" {
		return fmt.Errorf("%w: node_id/node_pub 必填", ErrRegistryInvalid)
	}
	if _, ok, err := r.Lookup(d.NodeID); err != nil {
		return err
	} else if ok {
		return fmt.Errorf("%w: %s 已存在（撤销后重新入网须先删除或换设备）", ErrDeviceNotEnrolled, d.NodeID)
	}
	if d.Version == 0 {
		d.Version = BundleVersion
	}
	if d.Status == "" {
		d.Status = DeviceStatusActive
	}
	if d.EnrolledAt.IsZero() {
		d.EnrolledAt = time.Now().UTC()
	}
	return writeJSON0600(r.path(d.NodeID), d)
}

// Revoke 把设备标为已撤销并记时间。已撤销再撤幂等（返回原记录）。
func (r *Registry) Revoke(nodeID string, now time.Time) (Device, error) {
	d, ok, err := r.Lookup(nodeID)
	if err != nil {
		return Device{}, err
	}
	if !ok {
		return Device{}, fmt.Errorf("%w: %s", ErrDeviceNotEnrolled, nodeID)
	}
	if d.Status == DeviceStatusRevoked {
		return d, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	d.Status = DeviceStatusRevoked
	t := now.UTC()
	d.RevokedAt = &t
	if err := writeJSON0600(r.path(nodeID), d); err != nil {
		return Device{}, err
	}
	return d, nil
}

// List 按 `node_id` 排序返回全部设备。
func (r *Registry) List() ([]Device, error) {
	ents, err := os.ReadDir(r.dir)
	if err != nil {
		return nil, fmt.Errorf("%w: 读目录失败: %v", ErrRegistryInvalid, err)
	}
	out := make([]Device, 0, len(ents))
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		d, ok, err := r.Lookup(id)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NodeID < out[j].NodeID })
	return out, nil
}

// ActiveCount 返回未撤销设备数（启动日志用）。
func (r *Registry) ActiveCount() (int, error) {
	all, err := r.List()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, d := range all {
		if d.Status == DeviceStatusActive {
			n++
		}
	}
	return n, nil
}

// Authenticate 判定一台设备能否接入：登记存在、未撤销、公钥与声明一致。
//
// 三个结论分开返回：调用方要按不同 reason 审计（未登记 / 已撤销 / 公钥不符是三种
// 事实，合并成 `AUTH_FAILED` 会让"有人拿别的机器冒充"与"这台机器被撤了"不可区分）。
func (r *Registry) Authenticate(nodeID, nodePubHex string) (Device, error) {
	d, ok, err := r.Lookup(nodeID)
	if err != nil {
		return Device{}, err
	}
	if !ok {
		return Device{}, fmt.Errorf("%w: %s", ErrDeviceNotEnrolled, nodeID)
	}
	if d.Status == DeviceStatusRevoked {
		return Device{}, fmt.Errorf("%w: %s", ErrDeviceRevoked, nodeID)
	}
	if !strings.EqualFold(d.NodePub, nodePubHex) {
		return Device{}, fmt.Errorf("%w: %s", ErrDevicePubMismatch, nodeID)
	}
	return d, nil
}

// Bundle 是客户端持有的入网材料。
//
// `NodeSeed` 是设备私钥，`HubPub`/`HubFP` 是入网时下发的服务端身份——客户端**必须**
// 用这两个值验 `challenge`/`welcome`，而不是连上后现取现信。
type Bundle struct {
	Version    int       `json:"version"`
	NodeID     string    `json:"node_id"`
	NodeSeed   string    `json:"node_seed"`
	NodePub    string    `json:"node_pub"`
	Name       string    `json:"name"`
	HubPub     string    `json:"hub_pub"`
	HubFP      string    `json:"hub_fp"`
	HubAddr    string    `json:"hub_addr"`
	EnrolledAt time.Time `json:"enrolled_at"`
}

// Identity 从 bundle 还原设备身份，并校验 seed 与登记的公钥一致。
func (b *Bundle) Identity() (deviceid.Identity, error) {
	seed, err := base64.RawURLEncoding.DecodeString(b.NodeSeed)
	if err != nil {
		seed, err = base64.StdEncoding.DecodeString(b.NodeSeed)
	}
	if err != nil {
		return deviceid.Identity{}, fmt.Errorf("wire: node_seed 不是 base64: %v", err)
	}
	id, err := deviceid.FromSeed(seed)
	if err != nil {
		return deviceid.Identity{}, err
	}
	if hex.EncodeToString(id.Pub) != b.NodePub {
		return deviceid.Identity{}, fmt.Errorf("wire: bundle 内 seed 与 node_pub 不配对")
	}
	if id.NodeID != b.NodeID {
		return deviceid.Identity{}, fmt.Errorf("wire: bundle 内 node_id 与 seed 派生值不符")
	}
	return id, nil
}

// HubPublic 返回 bundle 里钉住的 hub 公钥。
func (b *Bundle) HubPublic() (ed25519.PublicKey, error) {
	raw, err := hex.DecodeString(b.HubPub)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, errors.New("wire: bundle 的 hub_pub 不是 32 字节 hex")
	}
	return ed25519.PublicKey(raw), nil
}

// EnrollOptions 是入网参数。
type EnrollOptions struct {
	KeysDir string
	Name    string
	HubPub  ed25519.PublicKey
	HubFP   string
	HubAddr string
}

// Enroll 生成设备密钥、写注册表、返回要交给客户端的 bundle。
//
// 生成密钥与登记是同一次操作的两半：只生成不登记，客户端连上必被拒；只登记不
// 交付 bundle，私钥就留在了服务器上——两者都不允许分步执行。
func Enroll(o EnrollOptions) (*Bundle, Device, error) {
	if strings.TrimSpace(o.Name) == "" {
		return nil, Device{}, errors.New("wire: 设备名必填（日志与注册表靠它认人）")
	}
	reg, err := OpenRegistry(o.KeysDir)
	if err != nil {
		return nil, Device{}, err
	}
	id, err := deviceid.Generate()
	if err != nil {
		return nil, Device{}, err
	}
	if len(o.HubPub) != ed25519.PublicKeySize {
		return nil, Device{}, errors.New("wire: hub 公钥长度非法")
	}
	fp := o.HubFP
	if fp == "" {
		return nil, Device{}, errors.New("wire: hub 指纹必填（客户端要拿它比对）")
	}
	now := time.Now().UTC()
	d := Device{
		Version:    BundleVersion,
		NodeID:     id.NodeID,
		NodePub:    hex.EncodeToString(id.Pub),
		Name:       o.Name,
		EnrolledAt: now,
		Status:     DeviceStatusActive,
		HubFP:      fp,
	}
	if err := reg.Add(d); err != nil {
		return nil, Device{}, err
	}
	b := &Bundle{
		Version:    BundleVersion,
		NodeID:     id.NodeID,
		NodeSeed:   base64.RawURLEncoding.EncodeToString(id.Seed),
		NodePub:    d.NodePub,
		Name:       o.Name,
		HubPub:     hex.EncodeToString(o.HubPub),
		HubFP:      fp,
		HubAddr:    o.HubAddr,
		EnrolledAt: now,
	}
	return b, d, nil
}

// LoadBundle 读客户端 bundle。
func LoadBundle(path string) (*Bundle, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var b Bundle
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("wire: bundle 不是合法 JSON: %v", err)
	}
	if b.NodeSeed == "" || b.HubPub == "" {
		return nil, errors.New("wire: bundle 缺 node_seed/hub_pub")
	}
	return &b, nil
}

// SaveBundle 以 0600 写客户端 bundle。
func SaveBundle(path string, b *Bundle) error {
	if b == nil {
		return errors.New("wire: bundle 为 nil")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return writeJSON0600(path, json.RawMessage(raw))
}

// writeJSON0600 写 JSON 并设 0600（Windows 上仅映射为只读属性，已在文档写明）。
func writeJSON0600(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// DeviceCount 是给启动日志用的便捷函数：注册表不可读时返回 -1 与错误。
func DeviceCount(keysDir string) (int, error) {
	reg, err := OpenRegistry(keysDir)
	if err != nil {
		return -1, err
	}
	return reg.ActiveCount()
}
