// Package config 负责把启动参数解析成工作目录与配置，并校验形态一致性。
//
// 形态不进配置：带 --server（--hub 是同义写法）即以 Server 启动，不带即 Client；
// 工作目录只由 --workdir 或按形态的缺省值决定，不从配置或环境变量推断。
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/admin"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
	"github.com/jakylee/hornet-harness-plus/internal/harness/fsacl"
	"github.com/jakylee/hornet-harness-plus/internal/harness/health"
)

const (
	FileName   = "config.json"
	ModeServer = "server"
	ModeClient = "client"
	LockServer = "server.lock"
	LockClient = "client.lock"
	Schema     = 1
)

// 启动期拒绝的理由要可区分：报错说的是「该做什么」，不是「哪里出错」。
var (
	ErrWorkdirMissing = errors.New("工作目录不存在，请先执行 hornetharness init")
	ErrLockMissing    = errors.New("锁文件不存在，请先执行 hornetharness init")
	ErrModeMismatch   = errors.New("工作目录布局与启动形态不一致")
	ErrConfigMissing  = errors.New("配置文件不存在，请先执行 hornetharness init")
	ErrConfigMismatch = errors.New("配置与启动参数不一致")
)

// Server 是 Server 形态的专属配置。管理面端点与业务监听分开，二者不可互替。
type Server struct {
	Cell        string `json:"cell"`
	ServerID    string `json:"server_id"`
	AdminListen string `json:"admin_listen"`
	// ConsoleListen / ConsoleToken 是只读 Web 控制台（G-12b）。两者都非空才启动：
	// 端口必须回环、令牌必须显式给——没有默认令牌，也就没有"默认能打开的控制台"。
	ConsoleListen    string       `json:"console_listen,omitempty"`
	ConsoleToken     string       `json:"console_token,omitempty"`
	MinClientVersion string       `json:"min_client_version,omitempty"`
	Admin            admin.Config `json:"admin"`
	// Model 为空即以 echo 提供方运行（阶段 1/2 的形态），不装配模型治理。
	Model *Model `json:"model,omitempty"`
	// Admission 为空即按「不施加任何上限」运行：唯一准入点仍在，只是从不拒绝。
	Admission *Admission `json:"admission,omitempty"`
}

// 模型提供方形态。
const (
	ProviderHTTP = "http"
	ProviderFake = "fake"
)

// Model 是模型提供方配置。
//
// 不写默认端点、不写默认模型：缺了就是缺了，装配期拒启（config 校验）。
type Model struct {
	// Provider 取 `http`（OpenAI 兼容端点）或 `fake`（脚本化故障注入，只用于门禁与自测）。
	Provider string `json:"provider"`
	BaseURL  string `json:"base_url,omitempty"`
	Model    string `json:"model,omitempty"`
	// APIKeyEnv 是密钥所在的**环境变量名**，不是密钥本身：配置可入库存档，密钥不入库。
	APIKeyEnv string `json:"api_key_env,omitempty"`
	// TimeoutMS 是单次调用总预算（毫秒）：拨号与 TLS 握手同样受它约束，不继承
	// http.DefaultTransport 的 30s / 10s 隐藏上限。<=0 取 modelgw.DefaultHTTPTimeout。
	TimeoutMS int `json:"timeout_ms,omitempty"`
	// QuotaPerCall 是单次调用的预占额度（token 估算），进审批回执。
	QuotaPerCall float64 `json:"quota_per_call,omitempty"`
}

// Admission 是准入检查点的部署参数。数值为 0 表示该项不施加。
//
// `budget_hard_tokens` 用指针区分「没写」（nil，不判硬限）与「写了 0」（零额度，全部拒）：
// 这两件事在语义上相反，用 0 值兼表会把「零额度」悄悄变成「不限额」。
type Admission struct {
	RatePerSecond    float64  `json:"rate_per_second,omitempty"`
	Burst            int      `json:"burst,omitempty"`
	TenantQuota      int      `json:"tenant_quota,omitempty"`
	QuotaWindowSec   int      `json:"quota_window_seconds,omitempty"`
	MaxSessions      int      `json:"max_sessions,omitempty"`
	MaxSlots         int      `json:"max_slots,omitempty"`
	LeaseTTLSec      int      `json:"lease_ttl_seconds,omitempty"`
	BudgetHardTokens *float64 `json:"budget_hard_tokens,omitempty"`
}

// Client 是 Client 形态的专属配置。HubFP 必填：没有固定服务器身份就不出站。
type Client struct {
	Cell       string `json:"cell"`
	ClientID   string `json:"client_id"`
	HubAddr    string `json:"hub_addr"`
	HubFP      string `json:"hub_fp"`
	OutboxDir  string `json:"outbox_dir"`
	BundlePath string `json:"bundle_path,omitempty"`
	// TLS 为真时用原生 TLS 连接 Hub（规划 §15 阶段 1「Client 出站连接与 TLS（仅加密）」）。
	// TLS 只负责线缆加密：服务器身份仍由 bundle 里的 hub_fp / hub_pub 与握手签名固定，
	// 因此默认不校验证书链，需要时用 TLSRootCA 打开。
	TLS       bool   `json:"tls,omitempty"`
	TLSRootCA string `json:"tls_root_ca,omitempty"`
}

// Config 是工作目录下的单一配置文件，不含形态字段。
type Config struct {
	Schema int     `json:"schema"`
	Cell   string  `json:"cell"`
	Server *Server `json:"server,omitempty"`
	Client *Client `json:"client,omitempty"`
}

// ResolveWorkdir 解析工作目录：显式 --workdir 优先，否则按形态取缺省。
//
// 解析结果落在远程盘（UNC / 映射盘）上即拒启：审计与预占账本的「返回即已落盘」
// 在那种盘上不成立（A-04 §5.5），宁可起不来，也不要起来后账对不上。
func ResolveWorkdir(mode, explicit string) (string, error) {
	switch mode {
	case ModeServer, ModeClient:
	default:
		return "", fmt.Errorf("未知形态: %q", mode)
	}
	if strings.TrimSpace(explicit) != "" {
		abs, err := filepath.Abs(explicit)
		if err != nil {
			return "", err
		}
		if IsRemotePath(abs) {
			return "", fmt.Errorf("%w: %s", ErrRemotePath, abs)
		}
		return abs, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("解析用户主目录失败: %w", err)
	}
	dir := filepath.Join(home, ".hornetharness", mode)
	if IsRemotePath(dir) {
		return "", fmt.Errorf("%w: %s", ErrRemotePath, dir)
	}
	return dir, nil
}

// LockName 返回形态对应的锁文件名。锁文件是布局的一部分，不是运行期产物。
func LockName(mode string) string {
	if mode == ModeServer {
		return LockServer
	}
	return LockClient
}

// Default 生成 init 用的初始配置：路径全部取工作目录下的绝对路径。
func Default(dir, mode, repo, closureID string) Config {
	c := Config{Schema: Schema, Cell: "local"}
	if mode == ModeServer {
		ac := admin.Defaults()
		ac.Data = filepath.Join(dir, "data")
		ac.Keys = filepath.Join(dir, "keys")
		ac.Repo = repo
		ac.ClosureID = closureID
		c.Server = &Server{
			Cell:        "local",
			ServerID:    "server-1",
			AdminListen: "127.0.0.1:9444",
			Admin:       ac,
		}
		return c
	}
	c.Client = &Client{
		Cell:      "local",
		ClientID:  "client-1",
		HubAddr:   "127.0.0.1:9443",
		OutboxDir: filepath.Join(dir, "outbox"),
	}
	return c
}

// Init 建立工作目录布局：目录 0700、锁文件 0600、数据与日志子目录。
//
// 布局一旦建立即与形态绑定：目录里已有另一形态的锁文件时拒建，
// 因为「同一目录先当 Server 又当 Client」正是形态固定原则要排除的情形。
func Init(dir, mode string, c Config) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("建工作目录失败: %w", err)
	}
	other := LockClient
	if mode == ModeClient {
		other = LockServer
	}
	if _, err := os.Stat(filepath.Join(dir, other)); err == nil {
		return ErrModeMismatch
	}
	// 布局按形态分叉：Client 不建 data / keys——它不读 Server 数据目录，
	// 设备私钥在 bundle 里而不是自建密钥库；建了就等于给「先当 Client 再当 Server」留缝。
	subs := []string{"logs", filepath.Join("device", "inventory")}
	if mode == ModeServer {
		subs = append(subs, "data", "keys")
	} else {
		subs = append(subs, "outbox")
	}
	dirs := []string{dir}
	for _, s := range subs {
		p := filepath.Join(dir, s)
		if err := os.MkdirAll(p, 0o700); err != nil {
			return fmt.Errorf("建子目录 %s 失败: %w", s, err)
		}
		dirs = append(dirs, p)
	}
	lock := filepath.Join(dir, LockName(mode))
	if _, err := os.Stat(lock); errors.Is(err, os.ErrNotExist) {
		body, _ := json.Marshal(map[string]any{
			"mode":       mode,
			"created_at": time.Now().UTC().Format(time.RFC3339),
		})
		if err := os.WriteFile(lock, body, 0o600); err != nil {
			return fmt.Errorf("建锁文件失败: %w", err)
		}
	}
	path := filepath.Join(dir, FileName)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := Save(dir, c); err != nil {
			return err
		}
	}
	// Windows：把显式 DACL 落到目录与锁文件上（T-3-002 交付 2）。
	//
	// 放在 init 而不是 run：`os.Chmod` 在 Windows 只翻只读属性，0700/0600 落不到 ACL 上，
	// 实际生效的是父目录继承来的 ACE；而「谁建了这个目录」正是 init。重跑 init 即重新
	// 加固（幂等），因此老目录也能就地补上。
	// 失败即拒建：权限没落实就把目录交出去，等于让「布局已就位」这句话不成立。
	for _, p := range dirs {
		if _, err := fsacl.HardenDir(p); err != nil {
			return fmt.Errorf("加固目录 %s 失败: %w", p, err)
		}
	}
	if _, err := fsacl.HardenFile(lock); err != nil {
		return fmt.Errorf("加固锁文件失败: %w", err)
	}
	return nil
}

// CheckReady 在取锁之前确认布局就位：run 不建目录也不建锁，缺失即拒启。
func CheckReady(dir, mode string) error {
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return ErrWorkdirMissing
	}
	other := LockClient
	if mode == ModeClient {
		other = LockServer
	}
	if _, err := os.Stat(filepath.Join(dir, other)); err == nil {
		return ErrModeMismatch
	}
	if _, err := os.Stat(filepath.Join(dir, LockName(mode))); err != nil {
		return ErrLockMissing
	}
	return nil
}

// Load 读取配置文件。
func Load(dir string) (Config, error) {
	var c Config
	raw, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return c, ErrConfigMissing
		}
		return c, err
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, fmt.Errorf("配置解析失败: %w", err)
	}
	return c, nil
}

// Save 写配置文件：临时文件 → 原子 rename，权限 0600（配置里可能含地址与指纹）。
func Save(dir string, c Config) error {
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, FileName+".tmp")
	// 落盘顺序：写 → 文件 fsync → 关 → rename → 目录 fsync（A-05 同口径）。
	// `os.WriteFile` + `Rename` 少了文件 Sync：崩溃后可能拿到一个长度对、内容空的配置，
	// 而配置是启动的第一道门——它一空，后面的形态判定全是猜的。
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, FileName)); err != nil {
		return err
	}
	// 目录 fsync 在 Windows 上不可用（目录句柄不可 Flush），降级不阻断，但 Unix 上必须真做。
	if df, derr := os.Open(dir); derr == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}

// ValidateFor 校验形态所需的必填项，并确认配置里的数据路径与工作目录一致。
//
// 两者不一致时不「以参数为准」悄悄改：那会让同一目录出现两套数据根，
// 备份与审计都对不上账，因此一律拒启。
func (c Config) ValidateFor(mode, dir string) error {
	switch mode {
	case ModeServer:
		if c.Server == nil {
			return fmt.Errorf("%w: 缺少 server 配置", ErrConfigMismatch)
		}
		s := c.Server
		if strings.TrimSpace(s.Cell) == "" {
			return fmt.Errorf("%w: cell 必填", ErrConfigMismatch)
		}
		if strings.TrimSpace(s.Admin.Data) != filepath.Join(dir, "data") {
			return fmt.Errorf("%w: data 必须是工作目录下的 data", ErrConfigMismatch)
		}
		if strings.TrimSpace(s.Admin.Keys) != filepath.Join(dir, "keys") {
			return fmt.Errorf("%w: keys 必须是工作目录下的 keys", ErrConfigMismatch)
		}
		if strings.TrimSpace(s.Admin.Listen) == "" {
			return fmt.Errorf("%w: hub 监听地址必填", ErrConfigMismatch)
		}
		if strings.TrimSpace(s.Admin.ClosureID) == "" {
			return fmt.Errorf("%w: closure_id 必填", ErrConfigMismatch)
		}
		// 管理面只允许绑回环（规划 §5.6：`admin_listen` 是 loopback 的管理面）。
		// 空表示不开放管理面；一旦写了就必须是回环地址——绑到公网等于把 uptime、
		// 会话数与版本号直接对外，而这三个都不是公开信息。
		if v := strings.TrimSpace(s.AdminListen); v != "" {
			if !health.IsLoopback(v) {
				return fmt.Errorf("%w: admin_listen 只允许回环地址（实得 %q）", ErrConfigMismatch, v)
			}
		}
		// F-10（ADR-01 §2.6）：`min_client_version` 可选，一旦出现必须是严格 X.Y.Z。
		//
		// 在这里拒启而不是留到握手期才判：配置写错是**部署期**问题，让 Server 起不来
		// 比让它的每一个客户端都在握手时被拒更像话——后者看起来像客户端的问题。
		if v := strings.TrimSpace(s.MinClientVersion); v != "" {
			if _, ok := wire.ParseVersion(v); !ok {
				return fmt.Errorf("%w: min_client_version 必须是严格 MAJOR.MINOR.PATCH（实得 %q）", ErrConfigMismatch, v)
			}
		}
		// F-02：模型与准入是**可选段**，一旦出现就必须自洽。
		//
		// http 提供方缺 base_url 或 model 一律拒启：不猜厂商默认端点、不猜默认模型——
		// 猜错等于把请求（含用户正文）发往计划外的地方。
		if m := s.Model; m != nil {
			switch m.Provider {
			case ProviderHTTP:
				if strings.TrimSpace(m.BaseURL) == "" || strings.TrimSpace(m.Model) == "" {
					return fmt.Errorf("%w: model.provider=http 时 base_url 与 model 必填", ErrConfigMismatch)
				}
			case ProviderFake:
				// 假提供方只用于门禁与自测，不需要地址。
			default:
				return fmt.Errorf("%w: model.provider 只接受 http / fake（实得 %q）", ErrConfigMismatch, m.Provider)
			}
			if m.QuotaPerCall < 0 || m.TimeoutMS < 0 {
				return fmt.Errorf("%w: model.quota_per_call 与 timeout_ms 不能为负", ErrConfigMismatch)
			}
		}
		if a := s.Admission; a != nil {
			if a.RatePerSecond < 0 || a.Burst < 0 || a.TenantQuota < 0 || a.QuotaWindowSec < 0 ||
				a.MaxSessions < 0 || a.MaxSlots < 0 || a.LeaseTTLSec < 0 {
				return fmt.Errorf("%w: admission 各阈值不能为负（0 表示不施加）", ErrConfigMismatch)
			}
			if a.BudgetHardTokens != nil && *a.BudgetHardTokens < 0 {
				return fmt.Errorf("%w: admission.budget_hard_tokens 不能为负", ErrConfigMismatch)
			}
		}
	case ModeClient:
		if c.Client == nil {
			return fmt.Errorf("%w: 缺少 client 配置", ErrConfigMismatch)
		}
		cl := c.Client
		if strings.TrimSpace(cl.Cell) == "" || strings.TrimSpace(cl.ClientID) == "" {
			return fmt.Errorf("%w: cell 与 client_id 必填", ErrConfigMismatch)
		}
		if strings.TrimSpace(cl.HubAddr) == "" {
			return fmt.Errorf("%w: hub_addr 必填", ErrConfigMismatch)
		}
		if strings.TrimSpace(cl.HubFP) == "" {
			return fmt.Errorf("%w: hub_fp 必填（缺固定服务器身份不出站）", ErrConfigMismatch)
		}
		if strings.TrimSpace(cl.OutboxDir) != filepath.Join(dir, "outbox") {
			return fmt.Errorf("%w: outbox_dir 必须是工作目录下的 outbox", ErrConfigMismatch)
		}
	default:
		return fmt.Errorf("未知形态: %q", mode)
	}
	return nil
}
