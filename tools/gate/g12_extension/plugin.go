package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/factlayers"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/factsink"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/groupcommit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/pluginledger"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/pluginlifecycle"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/hubsvc"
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
	auditPath := filepath.Join(dir, "audit", "audit.ndjson")
	al, err := hubsvc.OpenAudit(auditPath, audit.ProfileStandard)
	if err != nil {
		t.fail("打开审计链失败：" + err.Error())
	}
	h, err := pluginhost.New(pluginhost.Options{
		Manifest: manifest, Signature: sign(t, priv, entries), Keys: keys,
		LedgerPath: ledgerPath, Now: time.Now,
		Audit: al, Session: "gate", SceneRef: "gate", UserID: "gate",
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

	// 插件事实必须落审计链（P6.4）：装载两条、卸载一条，摘要按底座口径复算。
	checkPluginAudit(t, auditPath)
	// 底座 pluginledger 演练交叉：状态回到装载前、两条审计事实、严格 LIFO。
	checkPluginLedgerChain(t, dir)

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

// checkPluginAudit 断言插件生命周期事实真的落在审计链上，且顺序与 payload 摘要可复算。
//
// 只断言 ndjson 账本是不够的：账本是运行形态的自证，审计链才是"谁在什么时候改变了
// 运行期能力面"的归因事实。两者必须由同一次装载动作产生。
func checkPluginAudit(t *testingT, auditPath string) {
	recs, err := factsink.ReadAudit(auditPath)
	if err != nil {
		t.fail("读审计链失败：" + err.Error())
		return
	}
	if _, err := audit.Verify(recs); err != nil {
		t.fail("审计链完整性校验失败：" + err.Error())
		return
	}
	loaded := make([]audit.Record, 0, 2)
	unloaded := make([]audit.Record, 0, 1)
	for _, r := range recs {
		switch r.Type {
		case audit.TypePluginLoaded:
			loaded = append(loaded, r)
		case audit.TypePluginUnloaded:
			unloaded = append(unloaded, r)
		}
	}
	if len(loaded) != 2 || len(unloaded) != 1 {
		t.fail(fmt.Sprintf("审计链应有 plugin/loaded 两条、plugin/unloaded 一条，实得 %d / %d", len(loaded), len(unloaded)))
		return
	}
	// 装载顺序 b→a；卸载发生在两次装载之后。
	wantOrder := []string{"probe.b", "probe.a"}
	for i, id := range wantOrder {
		d, err := audit.PayloadDigest(map[string]any{"plugins": []string{id}})
		if err != nil {
			t.fail("复算 payload 摘要失败：" + err.Error())
			return
		}
		if loaded[i].PayloadDigest != d {
			t.fail(fmt.Sprintf("第 %d 条 plugin/loaded 的摘要与 %s 不符", i+1, id))
		}
	}
	if unloaded[0].Ts < loaded[1].Ts {
		t.fail("plugin/unloaded 早于最后一次 plugin/loaded")
	}
}

// checkPluginLedgerChain 用底座 pluginledger 做一次「装载 → 卸载」演练，交叉核对：
// 状态必须回到装载前、两条审计事实、操作序严格 LIFO。
//
// 这是四包里的账本一项的真实使用点：pluginledger 的形态是"演练 + 落审计事实"，
// 不是"每次装载落一行"的运行时账本——这正是生产侧继续用 ndjson 链、而把归因
// 交给审计链的原因。
func checkPluginLedgerChain(t *testingT, dir string) {
	rt := factlayers.NewRuntime()
	w, err := rt.OpenWriter()
	if err != nil {
		t.fail("开运行事实写者失败：" + err.Error())
		return
	}
	ev, err := factsink.OpenEvents(filepath.Join(dir, "plugin", "facts.ndjson"))
	if err != nil {
		t.fail("开事件日志失败：" + err.Error())
		return
	}
	defer ev.Close()
	cm, err := groupcommit.NewCommitter(rt, w, ev.DurableSink(), 0)
	if err != nil {
		t.fail("建批提交器失败：" + err.Error())
		return
	}
	as, err := factsink.OpenAudit(filepath.Join(dir, "plugin", "ledger-audit.ndjson"))
	if err != nil {
		t.fail("开演练审计链失败：" + err.Error())
		return
	}
	defer as.Close()
	chain, err := audit.NewWithDensity(as.Sink(), 0)
	if err != nil {
		t.fail("建演练审计链失败：" + err.Error())
		return
	}
	lander, err := groupcommit.NewLander(chain, cm, 0)
	if err != nil {
		t.fail("建落盘器失败：" + err.Error())
		return
	}
	led, err := pluginledger.New(lander, "gate", "gate-scene", "gate", func() int64 { return time.Now().UnixMilli() })
	if err != nil {
		t.fail("建生命周期账本失败：" + err.Error())
		return
	}
	res, err := led.Run([]pluginlifecycle.Plugin{
		{ID: "probe.b", Apply: []string{"spill"}, Start: []pluginlifecycle.Effect{{ID: "open-spill", On: "open", Undo: "close"}}},
		{ID: "probe.a", Apply: []string{"memory"}},
	})
	if err != nil {
		t.fail("底座账本演练失败：" + err.Error())
		return
	}
	if res.Code != pluginledger.CodeOK || !res.Lifecycle.Restored {
		t.fail(fmt.Sprintf("底座账本演练未回到装载前：code=%s restored=%v", res.Code, res.Lifecycle.Restored))
	}
	if res.AuditRecords != 2 {
		t.fail(fmt.Sprintf("底座账本应落 2 条审计事实，实得 %d", res.AuditRecords))
	}
	if !pluginlifecycle.VerifyOrder(res.Lifecycle.Operations) {
		t.fail("底座账本的操作序不是严格 LIFO")
	}
}

func signManifest(t *testingT, priv ed25519.PrivateKey, keyID string, entries []pluginhost.Entry) []byte {
	_ = priv
	return manifestBytes(t, keyID, entries)
}
