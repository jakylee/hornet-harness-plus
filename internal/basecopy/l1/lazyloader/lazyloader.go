// Package lazyloader 实现 P6.3 动作③：冷启动只装 L0 + `base-min` + 场景必需积木，
// `lazy_loadable` 插件首次使用时装载且校验 digest/lock，不重复装载
// （《权威方案》§12.3 F5、§12.7「懒加载完整性」、§15.1 `perf_hint.lazy_loadable`）。
//
// 出口条件「不漏块、不重复装载」在本包里被拆成三个可判定量：
//
//   - **不漏块**：场景声明的每个积木，要么在冷启动清单里、要么在 `lazy_loadable`
//     集合里；两者都不在即 `CONFIG_FORBIDDEN`（构建期缺口，不能推到首次使用时才炸）。
//   - **不重复装载**：同一 block 第二次 `Touch` 返回 `Loaded=false`（幂等命中），
//     且 `LoadCount` 恒为 1。
//   - **装载仍校验 digest 与 lock**：F5 明确「装载时仍校验 digest 与 lock」——
//     懒加载不是免检通道。digest 不符或 lock 未覆盖即拒绝装载并 `DEGRADED`
//     （§15.3 场景必需缺失 → DEGRADED）。
//
// 两个入口的分工必须分清，否则"校验过"会变成声明式自证：
//
//   - `New`：**声明式**入口，只按清单自洽性与 lock 字段判定，不读任何实际字节。
//     仅供向量、门禁的声明层判定使用；生产闭包装载不得调用它。
//   - `NewChecked`：**生产**入口，冷启动与懒加载都经 `ContentSource` 读实际字节
//     并复算摘要，摘要口径由调用方给出（闭包用 `blockmanifest.DeclarationDigest`，
//     插件安装用 `pluginsignature.ContentDigest`）。冷启动块校验失败时按 §15.3
//     分流：非场景必需（L0/L1）拒绝启动，场景必需进 DEGRADED 且不计入已装载。
//
// 本包不真正执行插件代码，只做装载编排与校验；真实执行在 P6.3 动作④的
// `nodeexec` 里验证链路。
package lazyloader

import (
	"fmt"
	"sort"
	"sync"
)

// 判定码：复用已登记码，不新增协议码。
const (
	CodeOK        = "OK"
	CodeForbidden = "CONFIG_FORBIDDEN"
	CodeInvalid   = "CONFIG_INVALID"
	// CodeDegraded 是 §15.3 场景状态，不是错误码。
	CodeDegraded = "DEGRADED"
)

// Block 是装载清单里的一项。
type Block struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	// Digest 是构建期固化的内容摘要，装载时必须逐字匹配。
	Digest string `json:"digest"`
	// LazyLoadable 对应 `perf_hint.lazy_loadable`（§15.1）。
	LazyLoadable bool `json:"lazy_loadable"`
	// SceneRequired 表示本场景必需（§15.3 场景必需缺失 → DEGRADED）。
	SceneRequired bool `json:"scene_required"`
}

// Manifest 是构建期固化的装载清单。
type Manifest struct {
	// ColdStart 是冷启动就要装载的积木 id（L0 + base-min + 场景必需非懒加载项）。
	ColdStart []string `json:"cold_start"`
	// Blocks 是本次闭包内全部积木（懒加载的也在内，只是延后装载）。
	Blocks []Block `json:"blocks"`
	// MaxBlocksLoaded 是冷启动装载块数上限（§12.2 `perf.max_blocks_loaded`）。
	MaxBlocksLoaded int `json:"max_blocks_loaded"`
	// LockDigests 是 lock 覆盖的 `id@version` → digest，装载时须命中。
	LockDigests map[string]string `json:"lock_digests"`
}

// Decision 是装载判定结果。
type Decision struct {
	Code   string `json:"code"`
	Field  string `json:"field,omitempty"`
	Detail string `json:"detail,omitempty"`
	// Loaded 表示本次调用是否真的执行了装载（幂等命中时为 false）。
	Loaded bool `json:"loaded"`
	// Degraded 表示按 §15.3 该场景进 DEGRADED 而非拒绝启动。
	Degraded bool `json:"degraded,omitempty"`
}

func deny(code, field, detail string) Decision {
	return Decision{Code: code, Field: field, Detail: detail}
}

// expectedDigest 返回某积木在 lock 里应有的摘要。
func (m Manifest) expectedDigest(b Block) (string, bool) {
	d, ok := m.LockDigests[b.ID+"@"+b.Version]
	return d, ok
}

// Validate 校验清单自身是否自洽（构建期即应完成，运行期只读）。
//
// 四条：上限已声明；冷启动清单无重复且都在 Blocks 内；场景积木不漏块；
// lock 覆盖全部积木。任一条不满足都属构建期缺口，按 `CONFIG_FORBIDDEN` 拒。
func Validate(m Manifest) Decision {
	if m.MaxBlocksLoaded <= 0 {
		return deny(CodeInvalid, "max_blocks_loaded",
			fmt.Sprintf("max_blocks_loaded 必须显式声明且 > 0（§12.2），实得 %d", m.MaxBlocksLoaded))
	}
	byID := make(map[string]Block, len(m.Blocks))
	for _, b := range m.Blocks {
		if b.ID == "" || b.Version == "" || b.Digest == "" {
			return deny(CodeInvalid, "blocks",
				fmt.Sprintf("积木的 id/version/digest 均不得为空（实得 %+v）", b))
		}
		if _, dup := byID[b.ID]; dup {
			return deny(CodeInvalid, "blocks", fmt.Sprintf("积木 %q 在清单内重复", b.ID))
		}
		byID[b.ID] = b
	}

	// 冷启动清单：无重复、都在 Blocks 内。
	seen := map[string]bool{}
	for _, id := range m.ColdStart {
		if seen[id] {
			return deny(CodeInvalid, "cold_start", fmt.Sprintf("冷启动清单含重复项 %q", id))
		}
		seen[id] = true
		if _, ok := byID[id]; !ok {
			return deny(CodeForbidden, "cold_start",
				fmt.Sprintf("冷启动清单的 %q 不在闭包积木集内", id))
		}
	}

	// 不漏块：每个积木要么冷启动、要么 lazy_loadable。
	for _, b := range m.Blocks {
		if !seen[b.ID] && !b.LazyLoadable {
			return deny(CodeForbidden, "blocks",
				fmt.Sprintf("积木 %q 既不在冷启动清单、也未标 lazy_loadable（会漏块）", b.ID))
		}
	}

	// lock 必须覆盖全部积木，且与 Block.Digest 一致（lock 是唯一事实源）。
	for _, b := range m.Blocks {
		want, ok := m.expectedDigest(b)
		if !ok {
			return deny(CodeForbidden, "lock_digests",
				fmt.Sprintf("积木 %q 未被 lock 覆盖（F5：懒加载仍须校验 lock）", b.ID))
		}
		if want != b.Digest {
			return deny(CodeForbidden, "digest",
				fmt.Sprintf("积木 %q 的 lock 摘要与声明不一致", b.ID))
		}
	}

	// 冷启动块数 ≤ 声明上限。
	if len(m.ColdStart) > m.MaxBlocksLoaded {
		return deny(CodeInvalid, "max_blocks_loaded",
			fmt.Sprintf("冷启动装载 %d 块超过声明上限 %d（F5 要求只装清单上的块）",
				len(m.ColdStart), m.MaxBlocksLoaded))
	}
	return Decision{Code: CodeOK}
}

// Loader 是懒加载器。零值不可用，须用 New。
type Loader struct {
	mu          sync.Mutex
	manifest    Manifest
	byID        map[string]Block
	src         *ContentSource // nil 表示声明式入口，不构成真实内容校验
	loaded      map[string]bool
	// coldIndex 记录冷启动已完成的装载，便于核对。
	coldIndex map[string]bool
	loadCount map[string]int
	degraded  map[string]string
}

// New 建立装载器。清单不自洽即返回错误（不允许带着构建期缺口进入运行期）。
func New(m Manifest) (*Loader, error) {
	if d := Validate(m); d.Code != CodeOK {
		return nil, fmt.Errorf("%s/%s: %s", d.Code, d.Field, d.Detail)
	}
	byID := make(map[string]Block, len(m.Blocks))
	for _, b := range m.Blocks {
		byID[b.ID] = b
	}
	l := &Loader{
		manifest: m, byID: byID,
		loaded: map[string]bool{}, coldIndex: map[string]bool{}, loadCount: map[string]int{},
	}
	// 冷启动装载：按清单顺序，全部成功才算冷启动完成。
	for _, id := range m.ColdStart {
		l.loaded[id] = true
		l.coldIndex[id] = true
		l.loadCount[id] = 1
	}
	return l, nil
}

// ContentSource 是真实内容校验的两个依赖：读字节、按调用方的口径算摘要。
//
// 摘要口径必须由调用方给：闭包装载算的是"声明摘要"，插件安装算的是
// "插件内容摘要"，两者的域标签不同。本包不内建任何一种，避免把两套口径
// 混成一个。
type ContentSource struct {
	Read   func(Block) ([]byte, error)
	Digest func([]byte) (string, error)
}

// NewChecked 建立**生产**装载器：冷启动与懒加载都必须读实际字节并复算摘要。
//
// 冷启动阶段的判定顺序（与 `Touch` 一致，但结论按 §15.3 分流）：
// lock 覆盖且与声明一致 → 读实际内容 → 复算摘要。任一失败：
//   - 非场景必需（L0/L1）→ 返回错误，拒绝启动（§15.3 第一、二级）；
//   - 场景必需 → 记入 `Degraded()`，不标记已装载，装载器仍可用（纯文本降级）。
//
// 这样"冷启动块也验实际内容"才是结构性的：只要走本入口，冷启动就不存在
// "只按清单标记已装载"的路径。
func NewChecked(m Manifest, src ContentSource) (*Loader, error) {
	if src.Read == nil || src.Digest == nil {
		return nil, fmt.Errorf("%s: 生产装载必须同时给出内容读取器与摘要口径", CodeInvalid)
	}
	if d := Validate(m); d.Code != CodeOK {
		return nil, fmt.Errorf("%s/%s: %s", d.Code, d.Field, d.Detail)
	}
	byID := make(map[string]Block, len(m.Blocks))
	for _, b := range m.Blocks {
		byID[b.ID] = b
	}
	l := &Loader{
		manifest: m, byID: byID, src: &src,
		loaded: map[string]bool{}, coldIndex: map[string]bool{}, loadCount: map[string]int{},
		degraded: map[string]string{},
	}
	for _, id := range m.ColdStart {
		b := byID[id]
		if d, ok := l.verify(b); !ok {
			if b.SceneRequired {
				l.degraded[id] = d.Detail
				continue
			}
			return nil, fmt.Errorf("%s/%s: %s", d.Code, d.Field, d.Detail)
		}
		l.loaded[id] = true
		l.coldIndex[id] = true
		l.loadCount[id] = 1
	}
	return l, nil
}

// verify 是冷启动与懒加载共用的**唯一**校验实现：lock → 实际内容 → 摘要。
// 返回的 Decision 只用于携带码/字段/说明，不代表"已装载"。
func (l *Loader) verify(b Block) (Decision, bool) {
	if want, ok := l.manifest.expectedDigest(b); !ok || want != b.Digest {
		return deny(CodeForbidden, "digest",
			fmt.Sprintf("积木 %q 的 lock 未覆盖或与声明不一致", b.ID)), false
	}
	content, err := l.src.Read(b)
	if err != nil {
		return deny(CodeForbidden, "content",
			fmt.Sprintf("积木 %q 实际内容读取失败: %v", b.ID, err)), false
	}
	got, err := l.src.Digest(content)
	if err != nil {
		return deny(CodeInvalid, "digest",
			fmt.Sprintf("积木 %q 摘要复算失败: %v", b.ID, err)), false
	}
	if got != b.Digest {
		return deny(CodeForbidden, "digest",
			fmt.Sprintf("积木 %q 的实际内容摘要 %s 与声明 %s 不符", b.ID, got, b.Digest)), false
	}
	return Decision{Code: CodeOK}, true
}

// ColdStartCount 返回冷启动装载块数（供 `check_perf` 核对 `max_blocks_loaded`）。
func (l *Loader) ColdStartCount() int { return len(l.coldIndex) }

// Touch 是"首次使用时装载"的入口。
//
// 返回 `Loaded=true` 表示本次真的装载了；已装载过则返回 `Loaded=false`（幂等命中，
// 不重复装载、不重复计入 loadCount）。这与"每次调用都返回 OK"不同——前者能证明
// 「不重复装载」，后者不能。
func (l *Loader) Touch(id string) Decision {
	b, ok := l.byID[id]
	if !ok {
		return deny(CodeForbidden, "id", fmt.Sprintf("积木 %q 不在闭包内（不得装载未固化积木）", id))
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.loaded[id] {
		return Decision{Code: CodeOK, Loaded: false}
	}
	// F5：懒加载不是免检通道——装载时仍校验 lock 与 digest。
	if l.src == nil {
		// 声明式入口：只判 lock 字段，不读内容。生产路径必须用 NewChecked。
		if want, ok := l.manifest.expectedDigest(b); !ok || want != b.Digest {
			if b.SceneRequired {
				return Decision{Code: CodeDegraded, Field: "digest", Degraded: true,
					Detail: fmt.Sprintf("积木 %q 的 digest/lock 校验失败，场景必需 → DEGRADED", id)}
			}
			return deny(CodeForbidden, "digest",
				fmt.Sprintf("积木 %q 的 digest/lock 校验失败，非必需 → 拒绝装载", id))
		}
	} else if d, ok := l.verify(b); !ok {
		if b.SceneRequired {
			l.degraded[id] = d.Detail
			return Decision{Code: CodeDegraded, Field: d.Field, Degraded: true,
				Detail: d.Detail + "；场景必需 → DEGRADED"}
		}
		return d
	}
	delete(l.degraded, id)
	l.loaded[id] = true
	l.loadCount[id] = 1
	return Decision{Code: CodeOK, Loaded: true}
}

// Loaded 报告某积木当前是否已装载。
func (l *Loader) Loaded(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.loaded[id]
}

// LoadCount 返回某积木被装载的次数（`不重复装载` 的判定量：恒 ≤ 1）。
func (l *Loader) LoadCount(id string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.loadCount[id]
}

// LazyIDs 返回全部 `lazy_loadable` 积木 id，按字典序。
func (l *Loader) LazyIDs() []string {
	var out []string
	for _, b := range l.manifest.Blocks {
		if b.LazyLoadable {
			out = append(out, b.ID)
		}
	}
	sort.Strings(out)
	return out
}

// PendingLazy 返回尚未装载的懒加载积木，按字典序（供 doctor 与验收核对）。
func (l *Loader) PendingLazy() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, b := range l.manifest.Blocks {
		if b.LazyLoadable && !l.loaded[b.ID] {
			out = append(out, b.ID)
		}
	}
	sort.Strings(out)
	return out
}

// Degraded 返回冷启动/懒加载阶段被判 DEGRADED 的积木及其原因，按 id 排序。
//
// 这些积木**未**装载（不在 `NotLoaded` 之外另算一份"已装载"），
// 场景按 §15.3 降级为纯文本可用，doctor 给修复命令。
func (l *Loader) Degraded() []DegradedBlock {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]DegradedBlock, 0, len(l.degraded))
	for id, why := range l.degraded {
		out = append(out, DegradedBlock{ID: id, Detail: why})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// DegradedBlock 是一条降级记录。
type DegradedBlock struct {
	ID     string `json:"id"`
	Detail string `json:"detail"`
}

// NotLoaded 返回闭包内尚未装载的积木（含懒加载），按字典序。
// 空切片即"不漏块"——每个块要么冷启动装了、要么被 Touch 装了。
func (l *Loader) NotLoaded() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, b := range l.manifest.Blocks {
		if !l.loaded[b.ID] {
			out = append(out, b.ID)
		}
	}
	sort.Strings(out)
	return out
}
