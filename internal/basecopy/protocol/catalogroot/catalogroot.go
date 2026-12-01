// Package catalogroot 实现 `catalog_root` 与 `session_contract_root` 的唯一字节口径
// （《权威方案》§7.3，`hbs/8`）。
//
// 口径（逐字取自定义处）：
//   - 按 `id` 的 UTF-8 字节序升序排序；`id` 重复 → `SCHEMA_INCOMPATIBLE`，不得静默去重；
//   - `leaf = SHA256(0x00‖JCS(catalog_entry_min))`；
//   - `merge(l,r) = SHA256(0x01‖l‖r)`，相邻两两归并；
//   - 奇数个 leaf 复制自身补足，禁止把单个 leaf 上提到上一层；单 leaf 也按 `merge(leaf,leaf)`；
//   - 空集 root = `SHA256("hbs/8|catalog|empty")`；
//   - `session_contract_root = SHA256(0x02‖JCS(sort_unique(ids)))`。
//
// 摘要对外统一 `sha256:` 前缀 + 小写十六进制（`Format`）；本包**不承载任何固定十六进制字面量**，
// 固定向量由 `tools/gen_catalog` 生成（C26）。
package catalogroot

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// 单字节域前缀（§7.3）。
const (
	prefixLeaf    = 0x00
	prefixMerge   = 0x01
	prefixSession = 0x02
)

// emptyDomainLabel 是空集 root 的可推导域标签。
const emptyDomainLabel = "hbs/8|catalog|empty"

// ErrDuplicateID 对应 `SCHEMA_INCOMPATIBLE`：`id` 重复。
var ErrDuplicateID = errors.New("catalogroot: id 重复（SCHEMA_INCOMPATIBLE），不得静默去重")

// ErrMissingID 表示条目缺 `id`。
var ErrMissingID = errors.New("catalogroot: 条目缺 id")

// Leaf 计算单条目的 leaf 摘要。
func Leaf(entry map[string]any) ([32]byte, error) {
	if _, ok := entry["id"].(string); !ok {
		return [32]byte{}, ErrMissingID
	}
	raw, err := jcs.Canonicalize(entry)
	if err != nil {
		return [32]byte{}, err
	}
	buf := make([]byte, 0, 1+len(raw))
	buf = append(buf, prefixLeaf)
	buf = append(buf, raw...)
	return sha256.Sum256(buf), nil
}

// Merge 计算两个摘要的归并结果。
func Merge(l, r [32]byte) [32]byte {
	buf := make([]byte, 0, 1+32+32)
	buf = append(buf, prefixMerge)
	buf = append(buf, l[:]...)
	buf = append(buf, r[:]...)
	return sha256.Sum256(buf)
}

// EmptyRoot 返回空集 root。
func EmptyRoot() [32]byte { return sha256.Sum256([]byte(emptyDomainLabel)) }

// entryID 取条目的 `id`。
func entryID(entry map[string]any) (string, error) {
	id, ok := entry["id"].(string)
	if !ok || id == "" {
		return "", ErrMissingID
	}
	return id, nil
}

// Root 计算条目集合的 `catalog_root`；排序、重复检测与奇数补足在此统一处理。
func Root(entries []map[string]any) ([32]byte, error) {
	if len(entries) == 0 {
		return EmptyRoot(), nil
	}
	ids := make([]string, 0, len(entries))
	byID := make(map[string]map[string]any, len(entries))
	for _, e := range entries {
		id, err := entryID(e)
		if err != nil {
			return [32]byte{}, err
		}
		if _, dup := byID[id]; dup {
			return [32]byte{}, fmt.Errorf("%w：%s", ErrDuplicateID, id)
		}
		byID[id] = e
		ids = append(ids, id)
	}
	sort.Strings(ids) // Go 字符串比较即 UTF-8 字节序，与 §7.3 一致

	level := make([][32]byte, 0, len(ids))
	for _, id := range ids {
		l, err := Leaf(byID[id])
		if err != nil {
			return [32]byte{}, err
		}
		level = append(level, l)
	}
	if len(level) == 1 {
		return Merge(level[0], level[0]), nil
	}
	for len(level) > 1 {
		// 每层独立判定奇数补足：补足后出现的层级仍可能是奇数，必须在每轮重判。
		if len(level)%2 == 1 {
			level = append(level, level[len(level)-1])
		}
		next := make([][32]byte, 0, len(level)/2)
		for i := 0; i < len(level); i += 2 {
			next = append(next, Merge(level[i], level[i+1]))
		}
		level = next
	}
	return level[0], nil
}

// SessionContractRoot 计算 `session_contract_root`：按 UTF-8 字节序去重排序后 JCS 进摘要。
func SessionContractRoot(caps []string) ([32]byte, error) {
	uniq := make([]string, 0, len(caps))
	seen := make(map[string]struct{}, len(caps))
	for _, c := range caps {
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		uniq = append(uniq, c)
	}
	sort.Strings(uniq)
	arr := make([]any, 0, len(uniq))
	for _, c := range uniq {
		arr = append(arr, c)
	}
	raw, err := jcs.Canonicalize(arr)
	if err != nil {
		return [32]byte{}, err
	}
	buf := make([]byte, 0, 1+len(raw))
	buf = append(buf, prefixSession)
	buf = append(buf, raw...)
	return sha256.Sum256(buf), nil
}

// Format 输出 `sha256:<小写十六进制>`。
func Format(root [32]byte) string {
	return "sha256:" + hex.EncodeToString(root[:])
}

// Equal 比较两个摘要。
func Equal(a, b [32]byte) bool { return bytes.Equal(a[:], b[:]) }
