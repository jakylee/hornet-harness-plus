package app

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/hubsvc"
	"github.com/jakylee/hornet-harness-plus/internal/harness/pluginbuiltin"
	"github.com/jakylee/hornet-harness-plus/internal/harness/pluginhost"
)

// memory.go 是「插件装配 + 记忆进回合」的装配面（T-3-005 收口、T-3-007 装配）。
//
// 记忆不再是 app 里直接 new 出来的对象，而是清单里的一个插件 `memory.durable`：
// 装它的顺序、版本、签名由构建期清单决定，装载/卸载落 `pluginledger.ndjson`。
// 这样"记忆开没开"和"插件装没装"是同一件事，不会出现"插件没装但记忆在跑"的半截状态。

// pluginSet 是一次装配的结果。
type pluginSet struct {
	Host   *pluginhost.Host
	Memory *pluginbuiltin.MemoryDurable
	Spill  *pluginbuiltin.ContextSpill
}

// openPlugins 读构建期三件套（清单 / 签名 / 公钥），装配并装载插件。
//
// 缺任何一件都拒绝启动：没有签名的清单等于"谁都能改插件集合"，
// 那比"插件系统还没上线"更糟——所以这里 fail-closed，宁可起不来。
func openPlugins(repo, dataDir string, audit *hubsvc.AuditLog, declared bool, sceneRef string) (*pluginSet, error) {
	base := filepath.Join(repo, "build")
	manifest, err := os.ReadFile(filepath.Join(base, "plugins.signed.json"))
	if err != nil {
		return nil, pluginErr("清单不可读", err)
	}
	sig, err := os.ReadFile(filepath.Join(base, "plugins.sig"))
	if err != nil {
		return nil, pluginErr("签名不可读", err)
	}
	pubLine, err := os.ReadFile(filepath.Join(base, "plugins.pub"))
	if err != nil {
		return nil, pluginErr("公钥不可读", err)
	}
	fields := strings.Fields(string(pubLine))
	if len(fields) != 2 {
		return nil, pluginErr("公钥形态不对（应为「key_id 公钥十六进制」）", nil)
	}
	raw, err := hex.DecodeString(fields[1])
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, pluginErr("公钥不可用", err)
	}
	keys := map[string]ed25519.PublicKey{fields[0]: ed25519.PublicKey(raw)}

	host, err := pluginhost.New(pluginhost.Options{
		Manifest: manifest, Signature: sig, Keys: keys,
		LedgerPath: filepath.Join(dataDir, "plugin", "pluginledger.ndjson"),
		// 插件事实落同一条审计链（P6.4）：装了什么、哪个版本、什么时候。
		Audit: audit, Session: "server-boot", SceneRef: sceneRef, UserID: "server",
	})
	if err != nil {
		return nil, err
	}
	mem := pluginbuiltin.NewMemoryDurable(dataDir, audit, declared, sceneRef)
	if err := host.Register(pluginbuiltin.MemoryDurableID, func() pluginhost.Plugin { return mem }); err != nil {
		return nil, err
	}
	spill := pluginbuiltin.NewContextSpill(dataDir)
	if err := host.Register(pluginbuiltin.ContextSpillID, func() pluginhost.Plugin { return spill }); err != nil {
		return nil, err
	}
	if err := host.LoadAll(context.Background()); err != nil {
		return nil, err
	}
	return &pluginSet{Host: host, Memory: mem, Spill: spill}, nil
}

// Close 逆序卸载并关账本。
func (s *pluginSet) Close() {
	if s == nil || s.Host == nil {
		return
	}
	_ = s.Host.Close(context.Background())
	_ = s.Host.CloseLedger()
}

func pluginErr(what string, err error) error {
	if err == nil {
		return &pluginhost.Error{Code: "PLUGIN_MANIFEST_INVALID", Detail: what}
	}
	return &pluginhost.Error{Code: "PLUGIN_MANIFEST_INVALID", Detail: what + "：" + err.Error()}
}

// memoryDeclared 读闭包里的场景声明 `settings.memory.default_recall`。
//
// 与 toolsAllow 同一条口径：生效值来自闭包（§5.4），装配处不写第二份常量；
// 读不到、类型不对、解析失败一律按「未声明」处理——召回是加法，默认必须是关的。
func memoryDeclared(repo, closureID string) bool {
	b, err := os.ReadFile(filepath.Join(repo, "dist", closureID, "closure.json"))
	if err != nil {
		return false
	}
	var cl struct {
		Effective struct {
			SettingsFlat map[string]any `json:"settings_flat"`
		} `json:"effective"`
	}
	if err := json.Unmarshal(b, &cl); err != nil {
		return false
	}
	switch v := cl.Effective.SettingsFlat["settings.memory.default_recall"].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	default:
		return false
	}
}
