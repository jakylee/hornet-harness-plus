// Package pluginhost 是插件运行时（G-12a）：构建期声明、固定顺序、签名校验、装载/卸载落账。
//
// 设计参照 dsh 的扩展立场（`packages/extensions` 与 `boot/plugin-manager` 的 README）：
//  1. **模型不能造插件**。dsh 原文是「no model tool creates dynamic definitions」——插件由
//     构建期清单声明，运行期只许"装已声明的"，不许"定义新的"。这里落成：清单外 id 一律
//     `PLUGIN_NOT_DECLARED`，`Seal` 之后再注册一律 `PLUGIN_RUNTIME_ADD_FORBIDDEN`。
//  2. **信任要可校验**。清单带 `key_id` 与 ed25519 签名，签名覆盖清单规范化字节；
//     公钥由调用方注入（构建期产物），本包不内嵌任何"临时开发密钥"。
//  3. **顺序是清单事实**，不靠注册先后。装载按 `(order, id)` 升序，失败回滚已装项。
//  4. **每一步留痕**。装载/卸载各写一行 `pluginledger.ndjson`，行间用 `prev` 串成链，
//     重开时校验链——"装了什么、什么时候、装的哪个版本"必须能被复算。
//
// 与 dsh 的差异（不照抄的部分）：dsh 用 `node:vm` 跑宿主半边并设 `vmTimeoutMs`；Go 里没有
// 等价的可撤销执行环境，因此本包**不执行外来的代码**——插件是编译进二进制的工厂，
// 清单只能选择"装哪些、什么顺序、什么版本"，不能引入新代码。这条差异写进证据文档。
package pluginhost

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"

	"encoding/json"
	"errors"
	"fmt"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/pluginsignature"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// 结论码：沿用 §14.3 风格的大写下划线码，新增码只在插件面出现。
const (
	CodeManifestInvalid    = "PLUGIN_MANIFEST_INVALID"
	CodeSignatureInvalid   = "PLUGIN_SIGNATURE_INVALID"
	CodeNotDeclared        = "PLUGIN_NOT_DECLARED"
	CodeRuntimeAdd         = "PLUGIN_RUNTIME_ADD_FORBIDDEN"
	CodeDuplicate          = "PLUGIN_DUPLICATE_ID"
	CodeLoadFailed         = "PLUGIN_LOAD_FAILED"
	CodeLedgerDegraded     = "PLUGIN_LEDGER_DEGRADED"
	CodeKeyUnknown         = "PLUGIN_KEY_UNKNOWN"
	CodeVersionMismatch    = "PLUGIN_VERSION_MISMATCH"
	SchemaForPluginManifes = "hornet-plugin-manifest/1"
)

// Error 是插件面的唯一错误形态；`Code` 可外发，`Detail` 只进日志与审计。
type Error struct {
	Code   string
	Detail string
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

func codeErr(code, format string, args ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// Plugin 是一个已编译进二进制的插件。Load/Unload 必须幂等友好：回滚会重复调用。
type Plugin interface {
	ID() string
	Load(ctx context.Context) error
	Unload(ctx context.Context) error
}

// Auditor 是审计链的最小写入口（hubsvc.AuditLog 满足）。
//
// 插件改变的是运行期可达能力面，所以「装了哪个、什么版本、什么时候」必须能归因到
// 审计链上（§17 把"扩展不落审计"列为反模式）。运行形态账本 `pluginledger.ndjson`
// 记的是可离线复算的链，审计链记的是可归因的事实——两者由同一次装载动作产生。
type Auditor interface {
	Append(rec audit.Record, payload any) (string, error)
}

// Entry 是清单里的一项。
type Entry struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Order   int    `json:"order"`
	Digest  string `json:"digest"`
}

// Manifest 是构建期清单。
type Manifest struct {
	Schema  string  `json:"schema"`
	KeyID   string  `json:"key_id"`
	Plugins []Entry `json:"plugins"`
}

// Digest 返回声明摘要：绑定"哪个 id 的哪个版本"，防止清单被改版本号绕过。
func Digest(id, version string) string {
	// 摘要口径由底座 pluginsignature 定义（A-07）：这里只负责拼"标识@版本"这个内容串。
	// 自己再写一遍 sha256 就是第二套口径——签出来的清单与底座对不上时，谁也说不清是谁错。
	return pluginsignature.ContentDigest(id + "@" + version)
}

// canonical 是签名覆盖的字节：插件按 id 排序后序列化，字段顺序由结构体固定。
func canonical(plugins []Entry) ([]byte, error) {
	cp := make([]Entry, len(plugins))
	copy(cp, plugins)
	sort.Slice(cp, func(i, j int) bool { return cp[i].ID < cp[j].ID })
	return json.Marshal(struct {
		Schema  string  `json:"schema"`
		Plugins []Entry `json:"plugins"`
	}{Schema: SchemaForPluginManifes, Plugins: cp})
}

// Options 是构造参数。
type Options struct {
	Manifest   []byte
	Signature  []byte // base64 或裸字节；base64 优先尝试
	Keys       map[string]ed25519.PublicKey
	LedgerPath string
	Now        func() time.Time

	// Audit 为 nil 时只写运行形态账本（门禁/单测的轻量路径）；生产装配必须给。
	Audit    Auditor
	Session  string
	SceneRef string
	UserID   string
}

// Host 是插件宿主。
type Host struct {
	mu        sync.Mutex
	entries   []Entry
	order     []string
	factories map[string]func() Plugin
	loaded    map[string]Plugin
	sealed    bool
	ledger    *ledger
	now       func() time.Time

	audit    Auditor
	session  string
	sceneRef string
	userID   string
}

// New 校验清单签名并返回宿主；未 Seal 前可以 Register。
func New(opt Options) (*Host, error) {
	if len(opt.Manifest) == 0 {
		return nil, codeErr(CodeManifestInvalid, "清单为空")
	}
	var m Manifest
	if err := json.Unmarshal(opt.Manifest, &m); err != nil {
		return nil, codeErr(CodeManifestInvalid, "清单不可解：%v", err)
	}
	if m.Schema != SchemaForPluginManifes {
		return nil, codeErr(CodeManifestInvalid, "schema=%q 不是 %s", m.Schema, SchemaForPluginManifes)
	}
	pub, ok := opt.Keys[m.KeyID]
	if !ok {
		return nil, codeErr(CodeKeyUnknown, "key_id=%q 不在可信公钥表里", m.KeyID)
	}
	payload, err := canonical(m.Plugins)
	if err != nil {
		return nil, codeErr(CodeManifestInvalid, "规范化失败：%v", err)
	}
	sig := opt.Signature
	if raw, derr := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig))); derr == nil && len(raw) == ed25519.SignatureSize {
		sig = raw
	}
	if len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, payload, sig) {
		return nil, codeErr(CodeSignatureInvalid, "清单签名与 key_id=%q 不匹配", m.KeyID)
	}
	seen := map[string]bool{}
	for _, e := range m.Plugins {
		if strings.TrimSpace(e.ID) == "" {
			return nil, codeErr(CodeManifestInvalid, "存在空 id")
		}
		if seen[e.ID] {
			return nil, codeErr(CodeDuplicate, "id=%q 重复声明", e.ID)
		}
		seen[e.ID] = true
		if e.Digest != Digest(e.ID, e.Version) {
			return nil, codeErr(CodeVersionMismatch, "id=%q 的 digest 与 id@version 不符（清单被改过版本号）", e.ID)
		}
	}
	now := opt.Now
	if now == nil {
		now = time.Now
	}
	lg, err := openLedger(opt.LedgerPath)
	if err != nil {
		return nil, err
	}
	entries := make([]Entry, len(m.Plugins))
	copy(entries, m.Plugins)
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Order != entries[j].Order {
			return entries[i].Order < entries[j].Order
		}
		return entries[i].ID < entries[j].ID
	})
	order := make([]string, 0, len(entries))
	for _, e := range entries {
		order = append(order, e.ID)
	}
	return &Host{
		entries: entries, order: order, factories: map[string]func() Plugin{},
		loaded: map[string]Plugin{}, ledger: lg, now: now,
		audit: opt.Audit, session: opt.Session, sceneRef: opt.SceneRef, userID: opt.UserID,
	}, nil
}

// Register 登记一个编译期工厂；Seal 之后调用返回 `PLUGIN_RUNTIME_ADD_FORBIDDEN`。
func (h *Host) Register(id string, factory func() Plugin) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sealed {
		return codeErr(CodeRuntimeAdd, "Seal 之后禁止注册 id=%q：插件由构建期清单决定，运行期不得加入", id)
	}
	if _, ok := h.factories[id]; ok {
		return codeErr(CodeDuplicate, "id=%q 已登记", id)
	}
	h.factories[id] = factory
	return nil
}

// Seal 封闭注册表：此后任何注册都被拒。
func (h *Host) Seal() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sealed = true
}

// Order 返回清单固定顺序（已按 order,id 排序）。
func (h *Host) Order() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, len(h.order))
	copy(out, h.order)
	return out
}

// LoadAll 按固定顺序装载清单内插件；任何失败都回滚已装项并返回错误。
func (h *Host) LoadAll(ctx context.Context) error {
	h.Seal()
	// 装载前先整体对账（底座 pluginloader）：清单顺序、binding、可用集合必须自洽。
	if err := h.checkLoader(); err != nil {
		return err
	}
	for _, id := range h.Order() {
		if err := h.loadOne(ctx, id); err != nil {
			_ = h.rollback(ctx)
			return err
		}
	}
	return nil
}

func (h *Host) loadOne(ctx context.Context, id string) error {
	h.mu.Lock()
	if _, ok := h.loaded[id]; ok {
		h.mu.Unlock()
		return nil
	}
	entry, ok := h.entryOf(id)
	if !ok {
		h.mu.Unlock()
		return codeErr(CodeNotDeclared, "id=%q 不在清单内：运行期不得装载未声明插件", id)
	}
	factory, ok := h.factories[id]
	h.mu.Unlock()
	if !ok {
		return codeErr(CodeNotDeclared, "id=%q 在清单内但没有编译期工厂", id)
	}
	p := factory()
	if err := p.Load(ctx); err != nil {
		return codeErr(CodeLoadFailed, "id=%q Load 失败：%v", id, err)
	}
	// 先落审计事实，再确认装载：审计链写不下去就不算"装上过"（fail-closed）。
	// 反过来（先记 loaded 再落审计）会留下"状态已变、链上无记录"的窗口。
	if err := h.landPlugin(audit.TypePluginLoaded, entry); err != nil {
		_ = p.Unload(ctx)
		return err
	}
	h.mu.Lock()
	h.loaded[id] = p
	h.mu.Unlock()
	return h.ledger.append("load", id, entry.Version, entry.Digest, h.now())
}

// rollback 逆序卸载已装项（失败也要把账写全，账写不下去就是降级而不是静默）。
func (h *Host) rollback(ctx context.Context) error {
	// 严格 LIFO：按**装载顺序**逆序卸，而不是按 id 字典序逆序。
	// 字典序只是碰巧对当前两个插件成立，第三个 `order` 不同的插件进来就会卸错依赖。
	h.mu.Lock()
	loadedOrder := make([]string, 0, len(h.loaded))
	ids := make([]string, 0, len(h.loaded))
	seen := map[string]bool{}
	orderSeen := map[string]bool{}
	for _, id := range h.order {
		if _, ok := h.loaded[id]; ok && !orderSeen[id] {
			orderSeen[id] = true
			loadedOrder = append(loadedOrder, id)
		}
	}
	for i := len(h.order) - 1; i >= 0; i-- {
		id := h.order[i]
		if _, ok := h.loaded[id]; ok && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	h.mu.Unlock()
	// 顺序自检：卸载序必须与真实装载序严格 LIFO（底座 pluginlifecycle 判定）。
	// 这是断言式检查——构造上本应恒真；一旦不真，说明有人改了遍历方式而没改语义。
	if !unloadOrderOK(loadedOrder, ids) {
		return fmt.Errorf("pluginhost: 卸载序不是严格 LIFO（装载 %v，卸载 %v）", loadedOrder, ids)
	}
	var firstErr error
	for _, id := range ids {
		if err := h.Unload(ctx, id); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Unload 卸载一个已装插件并落账。
func (h *Host) Unload(ctx context.Context, id string) error {
	h.mu.Lock()
	p, ok := h.loaded[id]
	entry, declared := h.entryOf(id)
	h.mu.Unlock()
	if !ok {
		return codeErr(CodeNotDeclared, "id=%q 未装载", id)
	}
	if err := p.Unload(ctx); err != nil {
		return codeErr(CodeLoadFailed, "id=%q Unload 失败：%v", id, err)
	}
	h.mu.Lock()
	delete(h.loaded, id)
	h.mu.Unlock()
	if !declared {
		return codeErr(CodeNotDeclared, "id=%q 卸载时已不在清单内", id)
	}
	if err := h.landPlugin(audit.TypePluginUnloaded, entry); err != nil {
		return err
	}
	return h.ledger.append("unload", id, entry.Version, entry.Digest, h.now())
}

// Instance 返回已装插件实例；未装载返回 (nil,false)。
//
// 为什么要有它：装配方需要拿到实例的能力（例如记忆插件的召回桥），
// 但"能不能装"仍由清单与宿主决定，调用方拿不到实例就没法绕过生命周期。
func (h *Host) Instance(id string) (Plugin, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p, ok := h.loaded[id]
	return p, ok
}

// Loaded 返回当前已装 id（按固定顺序）。
func (h *Host) Loaded() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.loaded))
	for _, id := range h.order {
		if _, ok := h.loaded[id]; ok {
			out = append(out, id)
		}
	}
	return out
}

// Close 逆序卸载全部（进程退出/装配失败时用）。
func (h *Host) Close(ctx context.Context) error {
	return h.rollback(ctx)
}

func (h *Host) entryOf(id string) (Entry, bool) {
	for _, e := range h.entries {
		if e.ID == id {
			return e, true
		}
	}
	return Entry{}, false
}

// landPlugin 把一条插件生命周期事实写进审计链。
//
// payload 与底座 pluginledger 的 land 同口径：{"plugins":[按 id 排序的 id]}——
// 门禁据此复算摘要，确认"审计链上这条"与"账本里那行"说的是同一批插件。
func (h *Host) landPlugin(typ string, e Entry) error {
	if h.audit == nil {
		return nil
	}
	if _, err := h.audit.Append(audit.Record{
		Type: typ, UserID: h.userID, Session: h.session, SceneRef: h.sceneRef,
	}, map[string]any{"plugins": []string{e.ID}}); err != nil {
		return codeErr(CodeLedgerDegraded, "%s 事实未落审计链：%v", typ, err)
	}
	return nil
}

// —— 账本 ——

type ledgerRow struct {
	Seq     int    `json:"seq"`
	Op      string `json:"op"`
	ID      string `json:"id"`
	Version string `json:"version,omitempty"`
	Digest  string `json:"digest,omitempty"`
	Prev    string `json:"prev"`
	Ts      int64  `json:"ts"`
}

type ledger struct {
	mu   sync.Mutex
	path string
	f    *os.File
	seq  int
	head string
}

func openLedger(path string) (*ledger, error) {
	l := &ledger{path: path}
	if path == "" {
		return l, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, codeErr(CodeLedgerDegraded, "账本目录不可用：%v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, codeErr(CodeLedgerDegraded, "读账本失败：%v", err)
	}
	prev := ""
	seq := 0
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var r ledgerRow
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			return nil, codeErr(CodeLedgerDegraded, "账本第 %d 行不可解：%v", seq+1, err)
		}
		if r.Prev != prev || r.Seq != seq+1 {
			return nil, codeErr(CodeLedgerDegraded, "账本链在 seq=%d 断裂", r.Seq)
		}
		prev = chainHash(line)
		seq = r.Seq
	}
	if err := sc.Err(); err != nil {
		return nil, codeErr(CodeLedgerDegraded, "读账本失败：%v", err)
	}
	l.seq, l.head = seq, prev
	return l, nil
}

func chainHash(line string) string {
	sum := sha256.Sum256([]byte(line))
	return hex.EncodeToString(sum[:])
}

func (l *ledger) append(op, id, version, digest string, now time.Time) error {
	if l.path == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r := ledgerRow{Seq: l.seq + 1, Op: op, ID: id, Version: version, Digest: digest, Prev: l.head, Ts: now.UnixMilli()}
	b, err := json.Marshal(r)
	if err != nil {
		return codeErr(CodeLedgerDegraded, "账本序列化失败：%v", err)
	}
	if l.f == nil {
		f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return codeErr(CodeLedgerDegraded, "打开账本失败：%v", err)
		}
		l.f = f
	}
	if _, err := l.f.Write(append(b, '\n')); err != nil {
		return codeErr(CodeLedgerDegraded, "写账本失败：%v", err)
	}
	if err := l.f.Sync(); err != nil {
		return codeErr(CodeLedgerDegraded, "账本 fsync 失败：%v", err)
	}
	l.seq++
	l.head = chainHash(string(b))
	return nil
}

// Close 关掉账本句柄。
func (h *Host) CloseLedger() error {
	if h.ledger == nil || h.ledger.f == nil {
		return nil
	}
	err := h.ledger.f.Close()
	h.ledger.f = nil
	return err
}

// VerifyLedger 校验账本链完整（门禁与运维自查共用）。
func VerifyLedger(path string) (int, error) {
	l, err := openLedger(path)
	if err != nil {
		return 0, err
	}
	return l.seq, nil
}
