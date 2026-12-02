// Package backup 是阶段 4 G-06 的备份核心：静默快照 + 清单 + 校验 + 保留。
//
// 备份不是"把目录复制一份"。它要能回答三个问题，且答案可复算：
//
//  1. 这份备份**包含什么**——文件集合、每份的 sha256、每个 ndjson 的行数与链头；
//  2. `cost/meter` **在不在**——缺了它恢复后金额真值丢失，RC-02 就无从对账，
//     所以 meters 缺失直接拒绝发布，而不是"尽力而为"；
//  3. 这份备份**还是不是当时那份**——Verify 重算哈希与集合，多一个、少一个、
//     改一个都要报出来（IC-07 的判定基础）。
//
// 本包只处理"数据目录 → 快照目录"这一段。排空、暂停接入与 readiness 降级属协调层，
// 由 app 装配；备份目录的目标校验（不得在数据目录内、不得在远程盘）在这里做，
// 因为这两个错误一旦放过，备份会把自身复制进自己、或者把账写到一个"返回即已落盘"不成立的盘上。
package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/harness/config"
)

// Schema 是备份清单的形态标识。
const Schema = "hornet-backup/1"

// 备份覆盖的文件：存在就纳入清单，缺失不报错——除了 meters.ndjson。
//
// 规划 §15 只把 `cost/meter` 写成硬条件（缺它恢复后金额真值丢失、RC-02 无从对账）。
// 其余文件是"有就必须在"：一台从没跑过回合的 Server 本来就没有 turns.ndjson，
// 把它列成必需会让首次备份直接失败，而那种失败没有任何运维动作可以补救。
var requiredFiles = []string{"audit.ndjson", "sessions.ndjson", "turns.ndjson", "meters.ndjson"}

// 缺了就拒绝发布的文件。
var hardRequired = []string{"meters.ndjson"}

// 递归纳入的目录（相对数据目录）。spill 是上下文溢写块，memory 是长期记忆日志，
// plugin 是插件账本；三者都是"恢复后必须能解释"的事实，不备份等于恢复后凭空少一段历史。
var requiredDirs = []string{"spill", "memory", "plugin"}

// FileEntry 是清单里的一个文件。
type FileEntry struct {
	Path   string `json:"path"` // 相对数据目录，统一正斜杠
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Checkpoint 是一个 ndjson 文件的行数与末行摘要。
//
// 末行摘要用行字节的 sha256：与各模块自建链的 prev 不一定是同一算法，但"备份那一刻
// 最后一行是什么"只需要可复算，不需要跨模块同构。
type Checkpoint struct {
	File  string `json:"file"`
	Lines int    `json:"lines"`
	Head  string `json:"head,omitempty"`
}

// Manifest 是备份清单（`hornet-backup/1`）。
type Manifest struct {
	Schema      string       `json:"schema"`
	Version     string       `json:"version"`
	CreatedAt   int64        `json:"created_at"` // unix 毫秒
	Files       []FileEntry  `json:"files"`
	Checkpoints []Checkpoint `json:"checkpoints"`
	// MeterEntries 是 meters.ndjson 的有效行数：恢复后 RC-02 用它对账。
	MeterEntries int `json:"meter_entries"`
}

// Options 是快照参数。
type Options struct {
	Version string
	Now     func() time.Time
}

// Snapshot 把 src 复制到 dst 并写出 manifest。
//
// 复制前对每个源文件 fsync：备份读的是 page cache 里的内容，"先 Sync 再快照"
// 才保证盘上那份与清单里那份是同一份（F-07 的耐久写在写侧保证，这里在读侧补一刀）。
func Snapshot(src, dst string, opt Options) (Manifest, error) {
	src, err := filepath.Abs(src)
	if err != nil {
		return Manifest{}, err
	}
	dst, err = filepath.Abs(dst)
	if err != nil {
		return Manifest{}, err
	}
	if err := checkTarget(src, dst); err != nil {
		return Manifest{}, err
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return Manifest{}, fmt.Errorf("backup: 建快照目录失败：%w", err)
	}

	for _, name := range hardRequired {
		p := filepath.Join(src, name)
		if st, err := os.Stat(p); err != nil || st.IsDir() {
			return Manifest{}, fmt.Errorf("backup: 必需文件 %s 不存在（缺 cost/meter 不发布备份）", name)
		}
	}

	rels, err := collect(src)
	if err != nil {
		return Manifest{}, err
	}

	now := time.Now
	if opt.Now != nil {
		now = opt.Now
	}
	m := Manifest{Schema: Schema, Version: opt.Version, CreatedAt: now().UnixMilli()}

	for _, rel := range rels {
		from := filepath.Join(src, filepath.FromSlash(rel))
		to := filepath.Join(dst, filepath.FromSlash(rel))
		size, sum, err := copyFile(from, to)
		if err != nil {
			return Manifest{}, err
		}
		m.Files = append(m.Files, FileEntry{Path: rel, Size: size, SHA256: sum})
		if strings.HasSuffix(rel, ".ndjson") {
			cp, err := checkpoint(dst, rel)
			if err != nil {
				return Manifest{}, err
			}
			m.Checkpoints = append(m.Checkpoints, cp)
			if rel == "meters.ndjson" {
				m.MeterEntries = cp.Lines
			}
		}
	}

	if m.MeterEntries == 0 {
		// 空 meters 与缺 meters 不同：空是"一次都没结算"，缺是"没备份到"。
		// 这里只对缺失报警；空文件在 isRequired 检查里已保证存在。
		m.MeterEntries = 0
	}

	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return Manifest{}, fmt.Errorf("backup: 清单序列化失败：%w", err)
	}
	mpath := filepath.Join(dst, "manifest.json")
	if err := writeSync(mpath, append(raw, '\n')); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// Verify 重算目录内容并与清单比对：多文件、少文件、改动、尺寸不符都报。
func Verify(dir string, m Manifest) error {
	if m.Schema != Schema {
		return fmt.Errorf("backup: 清单 schema=%q 不是 %s", m.Schema, Schema)
	}
	want := make(map[string]FileEntry, len(m.Files))
	for _, f := range m.Files {
		want[f.Path] = f
	}
	rels, err := collect(dir)
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(rels))
	for _, rel := range rels {
		if rel == "manifest.json" {
			continue
		}
		seen[rel] = true
		w, ok := want[rel]
		if !ok {
			return fmt.Errorf("backup: 清单外多出文件 %s", rel)
		}
		st, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return err
		}
		if st.Size() != w.Size {
			return fmt.Errorf("backup: %s 尺寸不符（清单 %d，实际 %d）", rel, w.Size, st.Size())
		}
		sum, err := fileSHA256(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return err
		}
		if sum != w.SHA256 {
			return fmt.Errorf("backup: %s 摘要不符（清单被改或被篡改）", rel)
		}
	}
	for rel := range want {
		if !seen[rel] {
			return fmt.Errorf("backup: 清单内文件缺失 %s", rel)
		}
	}
	if m.MeterEntries < 0 {
		return errors.New("backup: 清单的 meter_entries 为负")
	}
	return nil
}

// LoadManifest 读快照目录里的 manifest.json。
func LoadManifest(dir string) (Manifest, error) {
	var m Manifest
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return m, fmt.Errorf("backup: 清单不可读：%w", err)
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, fmt.Errorf("backup: 清单不可解：%w", err)
	}
	return m, nil
}

// Prune 在 root 下按目录名倒序保留最近 keep 份备份，返回被删除的目录名。
//
// 只处理 root 下形如 `backup-*` 的子目录；keep<=0 视为配置错误而不是"全删"——
// "保留 0 份"从来不是有意的运维动作，是配置写错了。
func Prune(root string, keep int) ([]string, error) {
	if keep <= 0 {
		return nil, fmt.Errorf("backup: 保留份数必须为正（实得 %d）", keep)
	}
	ents, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, e := range ents {
		if e.IsDir() && strings.HasPrefix(e.Name(), "backup-") {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	var removed []string
	for _, name := range names[min(keep, len(names)):] {
		if err := os.RemoveAll(filepath.Join(root, name)); err != nil {
			return removed, err
		}
		removed = append(removed, name)
	}
	return removed, nil
}

// checkTarget 拒掉两种目标：落在数据目录内（会把备份复制进自己）、落在远程盘（A-04 §5.5）。
func checkTarget(src, dst string) error {
	rel, err := filepath.Rel(src, dst)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("backup: 目标 %s 在数据目录内，备份会复制自身", dst)
	}
	if config.IsRemotePath(dst) {
		return fmt.Errorf("backup: 目标 %s 在远程盘上，「返回即已落盘」不成立", dst)
	}
	return nil
}

// collect 返回相对路径集合（正斜杠、字典序）：必需文件 + 递归目录下的普通文件。
func collect(root string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	add := func(rel string) {
		rel = filepath.ToSlash(rel)
		if !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	for _, name := range requiredFiles {
		st, err := os.Stat(filepath.Join(root, name))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if !st.IsDir() {
			add(name)
		}
	}
	for _, dir := range requiredDirs {
		base := filepath.Join(root, dir)
		if _, err := os.Stat(base); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		err := filepath.Walk(base, func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() {
				return nil
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return nil
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			add(rel)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(out)
	return out, nil
}

// copyFile 复制并 fsync，返回字节数与 sha256。源文件先 Sync：读的是盘上那份。
func copyFile(from, to string) (int64, string, error) {
	// Windows 的 FlushFileBuffers 要写权限：只读句柄 sync 会 Access denied。
	// 先按可写打开（自己写的数据文件本来就可写），拿不到写权限再退回只读并跳过 Sync——
	// 退回去的是"读侧补刀"这一步，不是"备份要不要做"。
	in, err := os.OpenFile(from, os.O_RDWR, 0)
	writable := true
	if err != nil {
		in, err = os.OpenFile(from, os.O_RDONLY, 0)
		writable = false
	}
	if err != nil {
		return 0, "", err
	}
	defer in.Close()
	if writable {
		if err := in.Sync(); err != nil {
			return 0, "", err
		}
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return 0, "", err
	}
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, "", err
	}
	h := sha256.New()
	n, cerr := io.Copy(io.MultiWriter(out, h), in)
	if cerr != nil {
		out.Close()
		return 0, "", cerr
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return 0, "", err
	}
	if err := out.Close(); err != nil {
		return 0, "", err
	}
	if err := dirSync(filepath.Dir(to)); err != nil {
		return 0, "", err
	}
	return n, "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// checkpoint 统计 ndjson 行数与末行摘要。空文件返回 0 行、无 head。
func checkpoint(dir, rel string) (Checkpoint, error) {
	cp := Checkpoint{File: rel}
	f, err := os.Open(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		return cp, err
	}
	defer f.Close()
	buf := make([]byte, 64*1024)
	var pending []byte
	lines := 0
	last := []byte(nil)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			for {
				i := indexByte(chunk, '\n')
				if i < 0 {
					pending = append(pending, chunk...)
					break
				}
				pending = append(pending, chunk[:i]...)
				if len(pending) > 0 {
					lines++
					last = append(last[:0], pending...)
				}
				pending = pending[:0]
				chunk = chunk[i+1:]
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return cp, err
		}
	}
	if len(pending) > 0 {
		lines++
		last = append(last[:0], pending...)
	}
	cp.Lines = lines
	if len(last) > 0 {
		sum := sha256.Sum256(last)
		cp.Head = "sha256:" + hex.EncodeToString(sum[:])
	}
	return cp, nil
}

func indexByte(b []byte, c byte) int {
	for i := range b {
		if b[i] == c {
			return i
		}
	}
	return -1
}

func writeSync(path string, raw []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return dirSync(filepath.Dir(path))
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// dirSync 刷目录项。Windows 上不能对目录 fsync，忽略该错误而不是假装做过。
func dirSync(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Sync(); err != nil && runtime.GOOS != "windows" {
		return err
	}
	return nil
}
