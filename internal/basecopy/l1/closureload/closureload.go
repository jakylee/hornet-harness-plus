// Package closureload 是**生产闭包装载入口**：从磁盘上真实存在的闭包产物装载，
// 每块都读实际声明字节、复算摘要、与 lock 逐字比对后才算装载
// （《权威方案》§12.3 F5、§12.7、§15.3）。
//
// 为什么需要独立一层：`lazyloader` 只负责"装哪些块、装几次、失败怎么分流"，
// 它不知道闭包产物长什么样；`closurebuild` 只负责构建期生成，不参与运行期读取。
// 若让装配代码各自拼 `lazyloader.Manifest`，很容易退回声明式 `lazyloader.New`
// （只比清单字段、不读内容），于是"冷启动也校验实际内容"就只剩一句注释。
// 本包把该装配固定下来，且只提供 `NewChecked` 这一条路径。
package closureload

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/blockmanifest"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/lazyloader"
)

// 判定码：装载期复用既有码，不新增协议码。
const (
	CodeOK        = "OK"
	CodeInvalid   = "CONFIG_INVALID"   // 产物缺失或自相矛盾
	CodeForbidden = "CONFIG_FORBIDDEN" // 未固化、未覆盖、内容与 lock 不符
)

// lockBlock 是 `closure.lock` 里的一行（只取装载需要的字段）。
type lockBlock struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Digest  string `json:"digest"`
	Source  string `json:"source"`
}

type lockDoc struct {
	ClosureID string      `json:"closure_id"`
	Blocks    []lockBlock `json:"blocks"`
}

type precomputeDoc struct {
	StartOrder   []string        `json:"start_order"`
	EagerLoad    []string        `json:"eager_load"`
	LazyLoadable map[string]bool `json:"lazy_loadable"`
}

// Block 是一块已装载积木的可核对记录。
type Block struct {
	ID            string `json:"id"`
	Version       string `json:"version"`
	Type          string `json:"type"`
	Digest        string `json:"digest"`
	LazyLoadable  bool   `json:"lazy_loadable"`
	SceneRequired bool   `json:"scene_required"`
	ColdStart     bool   `json:"cold_start"`
}

// Loaded 是一次生产闭包装载的结果。
type Loaded struct {
	ClosureID   string   `json:"closure_id"`
	ColdCount   int      `json:"cold_count"`
	Blocks      []Block  `json:"blocks"`
	DegradedIDs []string `json:"degraded_ids,omitempty"`
	Loader      *lazyloader.Loader
}

// Find 按 id 取块记录。
func (l Loaded) Find(id string) (Block, bool) {
	for _, b := range l.Blocks {
		if b.ID == id {
			return b, true
		}
	}
	return Block{}, false
}

// Load 从 `<repo>/dist/<closure-id>/` 装载闭包。
//
// 冷启动块（`eager_load`）在返回前全部通过内容校验：
//   - L1（及未标场景必需者）失败 → 返回错误，调用方不得启动（§15.3 前两级）；
//   - 场景必需（L2/L3）失败 → 记入 `DegradedIDs`，不标记已装载（§15.3 DEGRADED）。
//
// 懒加载块由调用方按需 `Touch`，首装同样读实际字节并复算摘要。
func Load(repo, closureID string) (*Loaded, error) {
	if strings.TrimSpace(closureID) == "" {
		return nil, fmt.Errorf("%s: 缺 closure_id", CodeInvalid)
	}
	dir := filepath.Join(repo, "dist", closureID)
	lock, err := readLock(filepath.Join(dir, "closure.lock"))
	if err != nil {
		return nil, err
	}
	pre, err := readPrecompute(filepath.Join(dir, "precompute.json"))
	if err != nil {
		return nil, err
	}
	if len(lock.Blocks) == 0 {
		return nil, fmt.Errorf("%s: closure.lock 无积木，不是可装载闭包", CodeInvalid)
	}
	if len(pre.StartOrder) != len(lock.Blocks) {
		return nil, fmt.Errorf("%s: start_order %d 项与 lock 积木 %d 项不一致",
			CodeInvalid, len(pre.StartOrder), len(lock.Blocks))
	}

	sources := make(map[string]string, len(lock.Blocks))
	manifest := lazyloader.Manifest{
		MaxBlocksLoaded: 0,
		LockDigests:     make(map[string]string, len(lock.Blocks)),
	}
	byKey := make(map[string]Block, len(lock.Blocks))
	for _, lb := range lock.Blocks {
		key := lb.ID + "@" + lb.Version
		typ, err := declarationType(repo, lb)
		if err != nil {
			return nil, err
		}
		sources[key] = lb.Source
		manifest.LockDigests[key] = lb.Digest
		lb2 := lazyloader.Block{
			ID: lb.ID, Version: lb.Version, Digest: lb.Digest,
			LazyLoadable: pre.LazyLoadable[key],
			// §15.3：L1 缺失=拒启；L2/L3 是场景声明的实现，缺失进 DEGRADED。
			SceneRequired: typ == "L2" || typ == "L3",
		}
		manifest.Blocks = append(manifest.Blocks, lb2)
		byKey[key] = Block{ID: lb.ID, Version: lb.Version, Type: typ, Digest: lb.Digest,
			LazyLoadable: lb2.LazyLoadable, SceneRequired: lb2.SceneRequired}
	}
	for _, key := range pre.EagerLoad {
		b, ok := byKey[key]
		if !ok {
			return nil, fmt.Errorf("%s: eager_load 的 %q 不在 lock 内（构建期缺口）", CodeForbidden, key)
		}
		manifest.ColdStart = append(manifest.ColdStart, b.ID)
		b.ColdStart = true
		byKey[key] = b
	}
	// 冷启动上限取 eager 数：装载清单自身能装下的块数就是它的上界。
	// 刻意**不**读 `perf.max_blocks_loaded`——那是运行期预算，缺省时不得由本包
	// 内建默认值掩盖（§12.2 不预置数值），真实读数由 `check_perf` 核对。
	manifest.MaxBlocksLoaded = len(manifest.ColdStart)
	if manifest.MaxBlocksLoaded < 1 {
		return nil, fmt.Errorf("%s: eager_load 为空，闭包无可装载块", CodeInvalid)
	}

	src := lazyloader.ContentSource{
		Read: func(b lazyloader.Block) ([]byte, error) {
			src, ok := sources[b.ID+"@"+b.Version]
			if !ok {
				return nil, fmt.Errorf("积木 %q 无 source 指针", b.ID)
			}
			return declarationBytes(repo, src, b.ID)
		},
		Digest: blockmanifest.DeclarationDigestBytes,
	}
	loader, err := lazyloader.NewChecked(manifest, src)
	if err != nil {
		return nil, err
	}

	out := &Loaded{ClosureID: closureID, ColdCount: loader.ColdStartCount(), Loader: loader}
	for _, b := range byKey {
		out.Blocks = append(out.Blocks, b)
	}
	sort.Slice(out.Blocks, func(i, j int) bool { return out.Blocks[i].ID < out.Blocks[j].ID })
	for _, d := range loader.Degraded() {
		out.DegradedIDs = append(out.DegradedIDs, d.ID)
	}
	sort.Strings(out.DegradedIDs)
	return out, nil
}

func readLock(path string) (lockDoc, error) {
	var lock lockDoc
	raw, err := os.ReadFile(path)
	if err != nil {
		return lock, fmt.Errorf("%s: 读 closure.lock 失败: %w", CodeInvalid, err)
	}
	if err := json.Unmarshal(raw, &lock); err != nil {
		return lock, fmt.Errorf("%s: closure.lock 解析失败: %w", CodeInvalid, err)
	}
	return lock, nil
}

func readPrecompute(path string) (precomputeDoc, error) {
	var pre precomputeDoc
	raw, err := os.ReadFile(path)
	if err != nil {
		return pre, fmt.Errorf("%s: 读 precompute.json 失败: %w", CodeInvalid, err)
	}
	if err := json.Unmarshal(raw, &pre); err != nil {
		return pre, fmt.Errorf("%s: precompute.json 解析失败: %w", CodeInvalid, err)
	}
	return pre, nil
}

// declarationBytes 按 `<path>#<block-id>` 指针取出该块的**原始声明字节**。
//
// 取原始 JSON 子文档而不是重新 marshal 结构体：要证明的是"盘上这段字节与
// lock 记录的摘要一致"，不是"我按结构体又拼了一遍"。字段增删会改变前者而
// 未必改变后者。
func declarationBytes(repo, source, id string) ([]byte, error) {
	path := source
	if i := strings.IndexByte(source, '#'); i >= 0 {
		path = source[:i]
	}
	if path == "" {
		return nil, fmt.Errorf("积木 %q 的 source 指针为空", id)
	}
	raw, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(path)))
	if err != nil {
		return nil, fmt.Errorf("%s: 读声明源 %s 失败: %w", CodeInvalid, path, err)
	}
	var doc struct {
		Blocks []json.RawMessage `json:"blocks"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%s: 解析声明源 %s 失败: %w", CodeInvalid, path, err)
	}
	for _, item := range doc.Blocks {
		var m map[string]any
		if err := json.Unmarshal(item, &m); err != nil {
			return nil, fmt.Errorf("%s: 解析 %s 内积木失败: %w", CodeInvalid, path, err)
		}
		if got, _ := m["id"].(string); got == id {
			return item, nil
		}
	}
	return nil, fmt.Errorf("%s: 声明源 %s 内没有积木 %q（lock 指向未固化的实现）", CodeForbidden, path, id)
}

// declarationType 取某块声明的 type（用于 §15.3 分级）。
func declarationType(repo string, b lockBlock) (string, error) {
	raw, err := declarationBytes(repo, b.Source, b.ID)
	if err != nil {
		return "", err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", fmt.Errorf("%s: 解析积木 %q 声明失败: %w", CodeInvalid, b.ID, err)
	}
	typ, _ := m["type"].(string)
	if typ == "" {
		return "", fmt.Errorf("%s: 积木 %q 声明缺 type", CodeInvalid, b.ID)
	}
	return typ, nil
}
