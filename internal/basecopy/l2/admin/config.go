// Package admin 是 Hub 的管理面（配置、身份材料、入网）。P13.1 只落地前两项：
// 配置装载与校验、Hub 身份密钥的生成与读取；入网（`node enroll`）随 P13.2。
//
// 配置形态取 **JSON**，不取 YAML：本仓库运行时依赖只允许标准库（《选型方案》§1.3），
// 手写 YAML 子集会让"管理员写错一行、程序猜一半"成为常态；JSON 能对未知字段
// 严格拒绝（`DisallowUnknownFields`），错在启动前而不是运行中。
//
// 三条启动期硬约束（`S25`、`decisions.md#D-124`）：
//   - 监听地址默认回环；非回环必须显式 `allow_plaintext_lan: true`，否则拒绝启动；
//   - 场景闭包 id 必填，不提供"猜一个最近闭包"的默认；
//   - 键目录缺省落在数据目录下，不写用户家目录（服务端材料跟数据一起搬）。
package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/secprofile"
)

// ErrConfigInvalid 对应启动期 `CONFIG_INVALID`：配置本身不可用，不重试即可解决。
var ErrConfigInvalid = errors.New("CONFIG_INVALID")

// Config 是 `hub.json` 的字段集。新增字段必须同时改本结构与 `Validate`。
type Config struct {
	// Listen 是监听地址，默认 `127.0.0.1:9443`。
	Listen string `json:"listen"`
	// Data 是数据目录（链、审计、会话索引、锁都在其下），默认 `./var`。
	Data string `json:"data"`
	// Keys 是密钥目录，默认 `<data>/keys`。
	Keys string `json:"keys"`
	// Repo 是仓库根（`dist/<closure-id>` 的上一级），默认当前目录。
	Repo string `json:"repo"`
	// ClosureID 是要装载的闭包，必填。
	ClosureID string `json:"closure_id"`
	// AllowPlaintextLAN 显式允许在非回环地址上明文监听（S25）。
	AllowPlaintextLAN bool `json:"allow_plaintext_lan"`
	// TLS 非 nil 时在监听口上启用原生 TLS（P17.2；S25 的对外前提之一，另一条是反代）。
	//
	// 语义边界：TLS 与 `allow_plaintext_lan` 互斥地表达"对外暴露"这一件事——
	// 非回环监听在 TLS 下无需开口子（加密已就位），明文下必须开口子并打警告。
	// 反代形态仍受支持：把后端监听留在回环、反代终结 TLS，本字段留空即可。
	TLS *TLSConfig `json:"tls,omitempty"`
	// SecurityProfile 是本端声明档位（§9.2 三档），默认 `standard`。
	//
	// 为什么放进配置而不是常量：同一份代码要在"家里 minimal"与"对外 strict"两种
	// 部署下跑，档位是部署事实，不是代码事实。
	SecurityProfile string `json:"security_profile"`
	// SecurityFloor 是接受的对端最低档，默认 `standard`；只有对外监听时生效（§6.4）。
	SecurityFloor string `json:"security_floor"`
}

// TLSConfig 是原生 TLS 监听的材料路径。
//
// 只收文件路径、不收内联 PEM：配置文件常被提交到版本库或贴进工单，
// 内联私钥等于把私钥散出去；路径可以指向 0600 的独立文件。
type TLSConfig struct {
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
}

// Defaults 返回可运行的最小配置；`ClosureID` 故意留空，由调用方或配置文件给出。
func Defaults() Config {
	return Config{
		Listen:          "127.0.0.1:9443",
		Data:            "var",
		Repo:            ".",
		SecurityProfile: "standard",
		SecurityFloor:   "standard",
	}
}

// Overrides 是命令行参数的覆盖集；nil 表示不改。
type Overrides struct {
	Listen            *string
	Data              *string
	Keys              *string
	Repo              *string
	ClosureID         *string
	AllowPlaintextLAN *bool
	SecurityProfile   *string
	SecurityFloor     *string
	TLSCertFile       *string
	TLSKeyFile        *string
}

// Apply 按"命令行 > 文件 > 默认"的优先级覆盖。
func (c Config) Apply(o Overrides) Config {
	if o.Listen != nil {
		c.Listen = *o.Listen
	}
	if o.Data != nil {
		c.Data = *o.Data
	}
	if o.Keys != nil {
		c.Keys = *o.Keys
	}
	if o.Repo != nil {
		c.Repo = *o.Repo
	}
	if o.ClosureID != nil {
		c.ClosureID = *o.ClosureID
	}
	if o.AllowPlaintextLAN != nil {
		c.AllowPlaintextLAN = *o.AllowPlaintextLAN
	}
	if o.SecurityProfile != nil {
		c.SecurityProfile = *o.SecurityProfile
	}
	if o.SecurityFloor != nil {
		c.SecurityFloor = *o.SecurityFloor
	}
	// 命令行给一半不算数：证书与私钥是一个整体，缺一个就回到"沿用配置文件"。
	if o.TLSCertFile != nil && o.TLSKeyFile != nil {
		c.TLS = &TLSConfig{CertFile: *o.TLSCertFile, KeyFile: *o.TLSKeyFile}
	}
	return c
}

// Load 读配置文件；`path == ""` 返回默认值（配合纯命令行启动）。
func Load(path string) (Config, error) {
	if strings.TrimSpace(path) == "" {
		return Defaults(), nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("%w: 读配置失败: %v", ErrConfigInvalid, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("%w: 解析配置失败（未知字段或语法错误）: %v", ErrConfigInvalid, err)
	}
	// 尾随内容（第二个 JSON 值）视为错误：多份配置并列时必须明确用哪一份。
	var extra any
	if err := dec.Decode(&extra); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("%w: 配置文件包含多余内容: %v", ErrConfigInvalid, err)
	} else if err == nil {
		return Config{}, fmt.Errorf("%w: 配置文件包含多余内容", ErrConfigInvalid)
	}
	return Defaults().Merge(c), nil
}

// Merge 用非空字段覆盖默认值，避免"文件里少写一行就把默认改成空串"。
func (c Config) Merge(o Config) Config {
	if o.Listen != "" {
		c.Listen = o.Listen
	}
	if o.Data != "" {
		c.Data = o.Data
	}
	if o.Keys != "" {
		c.Keys = o.Keys
	}
	if o.Repo != "" {
		c.Repo = o.Repo
	}
	if o.ClosureID != "" {
		c.ClosureID = o.ClosureID
	}
	if o.AllowPlaintextLAN {
		c.AllowPlaintextLAN = true
	}
	if o.SecurityProfile != "" {
		c.SecurityProfile = o.SecurityProfile
	}
	if o.SecurityFloor != "" {
		c.SecurityFloor = o.SecurityFloor
	}
	if o.TLS != nil && o.TLS.CertFile != "" && o.TLS.KeyFile != "" {
		c.TLS = &TLSConfig{CertFile: o.TLS.CertFile, KeyFile: o.TLS.KeyFile}
	}
	return c
}

// Normalize 补派生默认值并转绝对路径；不判合法性。
func (c Config) Normalize() (Config, error) {
	abs := func(p string) (string, error) {
		if p == "" {
			return "", nil
		}
		return filepath.Abs(p)
	}
	var err error
	if c.Data, err = abs(c.Data); err != nil {
		return Config{}, fmt.Errorf("%w: 数据目录路径非法: %v", ErrConfigInvalid, err)
	}
	if c.Keys == "" {
		c.Keys = filepath.Join(c.Data, "keys")
	} else if c.Keys, err = abs(c.Keys); err != nil {
		return Config{}, fmt.Errorf("%w: 密钥目录路径非法: %v", ErrConfigInvalid, err)
	}
	if c.Repo, err = abs(c.Repo); err != nil {
		return Config{}, fmt.Errorf("%w: 仓库路径非法: %v", ErrConfigInvalid, err)
	}
	if c.TLS != nil {
		if c.TLS.CertFile, err = abs(c.TLS.CertFile); err != nil {
			return Config{}, fmt.Errorf("%w: TLS 证书路径非法: %v", ErrConfigInvalid, err)
		}
		if c.TLS.KeyFile, err = abs(c.TLS.KeyFile); err != nil {
			return Config{}, fmt.Errorf("%w: TLS 私钥路径非法: %v", ErrConfigInvalid, err)
		}
	}
	// 档位留空取默认：`Defaults()` 只服务"文件缺行"的场景，而调用方若直接构造
	// `Config{}`（测试与嵌入式装配常见），留空必须等价于 standard，否则每个装配点
	// 都得重复写一次默认值。
	if c.SecurityProfile == "" {
		c.SecurityProfile = string(secprofile.Standard)
	}
	if c.SecurityFloor == "" {
		c.SecurityFloor = string(secprofile.Standard)
	}
	return c, nil
}

// Validate 只判"能不能按这条配置起服务"，不判端口是否已被占用（那是绑定期的事）。
func (c Config) Validate() error {
	if strings.TrimSpace(c.ClosureID) == "" {
		return fmt.Errorf("%w: 缺 closure_id", ErrConfigInvalid)
	}
	if c.Data == "" {
		return fmt.Errorf("%w: 缺 data", ErrConfigInvalid)
	}
	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("%w: listen 不是 host:port: %v", ErrConfigInvalid, err)
	}
	if port == "" {
		return fmt.Errorf("%w: listen 缺端口", ErrConfigInvalid)
	}
	// 空串等价于默认 `standard`（`Normalize` 会补齐）：这样 `Config{}`/`Defaults()`
	// 两种构造都能过，不必让每个装配点重复写默认值；非空才判是否在谱系内。
	if c.SecurityProfile != "" && !secprofile.Profile(c.SecurityProfile).Known() {
		return fmt.Errorf("%w: 未知 security_profile %q（只有 minimal/standard/strict）", ErrConfigInvalid, c.SecurityProfile)
	}
	if c.SecurityFloor != "" && !secprofile.Profile(c.SecurityFloor).Known() {
		return fmt.Errorf("%w: 未知 security_floor %q（只有 minimal/standard/strict）", ErrConfigInvalid, c.SecurityFloor)
	}
	if c.TLS != nil {
		// 只判结构；文件是否存在/是否配对交给启动期（Validate 不碰文件系统）。
		if strings.TrimSpace(c.TLS.CertFile) == "" || strings.TrimSpace(c.TLS.KeyFile) == "" {
			return fmt.Errorf("%w: tls 需同时给 cert_file 与 key_file", ErrConfigInvalid)
		}
	}
	if !isLoopbackHost(host) && c.TLS == nil && !c.AllowPlaintextLAN {
		return fmt.Errorf("%w: 监听非回环地址 %q 需 tls 或显式 allow_plaintext_lan=true（S25）", ErrConfigInvalid, host)
	}
	return nil
}

// TLSEnabled 报告是否按原生 TLS 监听（反代形态下为 false：TLS 由反代终结）。
func (c Config) TLSEnabled() bool { return c.TLS != nil }

// LoopbackListen 报告监听地址是否只在本机回环上（用于"明文放行需告警"的判定）。
func (c Config) LoopbackListen() bool {
	h, _, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return false
	}
	return isLoopbackHost(h)
}

func isLoopbackHost(h string) bool {
	switch h {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return false
}
