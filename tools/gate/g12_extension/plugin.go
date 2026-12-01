package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/harness/pluginhost"
)

// probe 是门禁用的最小插件：只记录自己是否被装载/卸载过。
type probe struct {
	id     string
	loaded *[]string
	unload int
	failOn bool
}

func (p *probe) ID() string { return p.id }

func (p *probe) Load(ctx context.Context) error {
	if p.failOn {
		return fmt.Errorf("probe %s 故意失败", p.id)
	}
	if p.loaded != nil {
		*p.loaded = append(*p.loaded, p.id)
	}
	return nil
}

func (p *probe) Unload(ctx context.Context) error {
	p.unload++
	return nil
}

// checkPlugins 断言 G-12a 三条判据：构建期固定顺序与签名、装载/卸载落账、禁运行期动态加入。
func checkPlugins(dir string) {
	t := &testingT{name: "G-12a 插件"}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.fail("生成签名密钥失败：" + err.Error())
	}
	keys := map[string]ed25519.PublicKey{"gate-key": pub}

	// 顺序由 order 决定，与注册顺序相反：注册 a(20) 再 b(10)，装载必须是 b→a。
	entries := []pluginhost.Entry{
		{ID: "probe.a", Version: "0.1.0", Order: 20},
		{ID: "probe.b", Version: "0.1.0", Order: 10},
	}
	for i := range entries {
		entries[i].Digest = pluginhost.Digest(entries[i].ID, entries[i].Version)
	}
	manifest := signManifest(t, priv, "gate-key", entries)

	ledgerPath := dir + "/plugin/pluginledger.ndjson"
	h, err := pluginhost.New(pluginhost.Options{
		Manifest: manifest, Signature: sign(t, priv, entries), Keys: keys,
		LedgerPath: ledgerPath, Now: time.Now,
	})
	if err != nil {
		t.fail("合法清单被拒：" + err.Error())
	}
	var loaded []string
	if err := h.Register("probe.a", func() pluginhost.Plugin {
		return &probe{id: "probe.a", loaded: &loaded}
	}); err != nil {
		t.fail("注册 probe.a 失败：" + err.Error())
	}
	if err := h.Register("probe.b", func() pluginhost.Plugin {
		return &probe{id: "probe.b", loaded: &loaded}
	}); err != nil {
		t.fail("注册 probe.b 失败：" + err.Error())
	}
	if err := h.LoadAll(context.Background()); err != nil {
		t.fail("装载失败：" + err.Error())
	}
	if got := strings.Join(loaded, ","); got != "probe.b,probe.a" {
		t.fail("装载顺序为 " + got + "，应为 probe.b,probe.a（按 order 而非注册顺序）")
	}
	if got := strings.Join(h.Order(), ","); got != "probe.b,probe.a" {
		t.fail("清单顺序为 " + got)
	}

	// 运行期加插件必须被拒（dsh 的「模型不能造插件」在 Go 侧就是这么落的）。
	if err := h.Register("probe.late", func() pluginhost.Plugin { return &probe{id: "probe.late"} }); err == nil {
		t.fail("Seal 之后注册未被拒")
	} else if !strings.Contains(err.Error(), pluginhost.CodeRuntimeAdd) {
		t.fail("Seal 之后注册返回了非预期错误：" + err.Error())
	}

	// 卸载落账 + 账本链完整。
	if err := h.Unload(context.Background(), "probe.a"); err != nil {
		t.fail("卸载失败：" + err.Error())
	}
	if n, err := pluginhost.VerifyLedger(ledgerPath); err != nil || n != 3 {
		t.fail(fmt.Sprintf("账本应为 3 行且链完整，实得 %d 行 err=%v", n, err))
	}

	// 清单里有、但二进制里没有工厂的 id：装载必须失败并回滚。
	onlyA := []pluginhost.Entry{entries[0]}
	onlyA[0].Digest = pluginhost.Digest(onlyA[0].ID, onlyA[0].Version)
	h2, err := pluginhost.New(pluginhost.Options{
		Manifest: signManifest(t, priv, "gate-key", onlyA), Signature: sign(t, priv, onlyA),
		Keys: keys, LedgerPath: dir + "/plugin/h2.ndjson", Now: time.Now,
	})
	if err != nil {
		t.fail("第二份清单被拒：" + err.Error())
	}
	if err := h2.LoadAll(context.Background()); err == nil {
		t.fail("清单内无工厂的 id 装载未报错")
	} else if !strings.Contains(err.Error(), pluginhost.CodeNotDeclared) {
		t.fail("无工厂装载返回非预期错误：" + err.Error())
	}

	// 改版本号但不重签：必须被签名/摘要拦下。
	bad := []pluginhost.Entry{{ID: "probe.a", Version: "9.9.9", Order: 20}}
	bad[0].Digest = pluginhost.Digest("probe.a", "0.1.0")
	if _, err := pluginhost.New(pluginhost.Options{
		Manifest: signManifest(t, priv, "gate-key", bad), Signature: sign(t, priv, bad),
		Keys: keys, LedgerPath: dir + "/plugin/bad.ndjson", Now: time.Now,
	}); err == nil {
		t.fail("版本号被改的清单未被拦下")
	}

	// 未知 key_id 必须被拒（信任来自构建期公钥表，不来自清单自述）。
	good := []pluginhost.Entry{entries[0]}
	good[0].Digest = pluginhost.Digest(good[0].ID, good[0].Version)
	if _, err := pluginhost.New(pluginhost.Options{
		Manifest: signManifest(t, priv, "gate-key", good), Signature: sign(t, priv, good),
		Keys: map[string]ed25519.PublicKey{}, LedgerPath: dir + "/plugin/k.ndjson", Now: time.Now,
	}); err == nil || !strings.Contains(err.Error(), pluginhost.CodeKeyUnknown) {
		t.fail("未知 key_id 未被拒")
	}
	_ = h.CloseLedger()
	_ = h2.CloseLedger()
}

func manifestBytes(t *testingT, keyID string, entries []pluginhost.Entry) []byte {
	m := map[string]any{
		"schema":  pluginhost.SchemaForPluginManifes,
		"key_id":  keyID,
		"plugins": entries,
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.fail("清单序列化失败：" + err.Error())
	}
	return b
}

func sign(t *testingT, priv ed25519.PrivateKey, entries []pluginhost.Entry) []byte {
	payload := canonicalForSign(t, entries)
	return ed25519.Sign(priv, payload)
}

// canonicalForSign 与 pluginhost 内部规范化一致：按 id 排序、只含 schema 与 plugins。
func canonicalForSign(t *testingT, entries []pluginhost.Entry) []byte {
	cp := make([]pluginhost.Entry, len(entries))
	copy(cp, entries)
	for i := 0; i < len(cp); i++ {
		for j := i + 1; j < len(cp); j++ {
			if cp[j].ID < cp[i].ID {
				cp[i], cp[j] = cp[j], cp[i]
			}
		}
	}
	b, err := json.Marshal(struct {
		Schema  string             `json:"schema"`
		Plugins []pluginhost.Entry `json:"plugins"`
	}{Schema: pluginhost.SchemaForPluginManifes, Plugins: cp})
	if err != nil {
		t.fail("签名载荷序列化失败：" + err.Error())
	}
	return b
}

func signManifest(t *testingT, priv ed25519.PrivateKey, keyID string, entries []pluginhost.Entry) []byte {
	_ = priv
	return manifestBytes(t, keyID, entries)
}
