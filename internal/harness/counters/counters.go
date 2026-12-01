// Package counters 给管理面 `/status` 提供只读计数器：会话与回合。
//
// 为什么需要一层单独的数据源（规划 §15 阶段 2 遗留「管理面计数器」）：
// `/status` 要回答的是「这台 Server 现在有多少会话、多少个回合」，但会话索引与回合账本
// 都是**写侧**结构——会话索引只有追加端，回合账本只有去重查询与条目数。把读数硬塞进
// 写侧会带来两个后果：要么为读数给写链加锁（拖慢回合），要么为读数建第二份真值
// （迟早与盘上不一致）。
//
// 因此这里的纪律是三条：
//  1. **不建任何东西**：数据目录或索引文件不存在就报 0，不 mkdir、不 touch——
//     读路径顺手建目录会让「目录本该由 init 建」这条布局判据失效；
//  2. **不碰写链的锁**：会话数按「盘上完整行数」读，用独立只读句柄；回合数直接用
//     账本自己的条目数（O(1)，不落 IO）；
//  3. **按文件变化缓存**：`/status` 会被反复抓取，同一份未变化的索引不重复扫。
//
// 注意语义边界：这里的 `sessions` 是**会话索引的条数**（累计就绪会话），不是「当前在线
// 连接数」。在线连接是运维层指标（规划 §11 的 `hornetharness_sessions_online`），
// 需要连接表参与，不在只读管理面的口径里。文档与门禁都按这个口径断言。
package counters

import (
	"bufio"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Counters 是 `/status` 的计数器数据源。零值不可用，须经 New 构造。
type Counters struct {
	dataDir string
	turns   func() int64

	mu     sync.Mutex
	seen   bool
	size   int64
	mod    time.Time
	cached int
}

// New 建一个计数器；`turns` 是回合条目数（通常直接接账本的 Len）。
func New(dataDir string, turns func() int64) *Counters {
	return &Counters{dataDir: dataDir, turns: turns}
}

// Sessions 返回会话索引里的完整记录数。
//
// 只数换行符：写入端一条记录一次 `Write`，末尾带 `\n`；正在写的半行还没有换行符，
// 因此「换行符个数」天然把未完成的记录排除在外，不需要重试或加锁。
func (c *Counters) Sessions() int {
	if c == nil {
		return 0
	}
	path := filepath.Join(c.dataDir, "sessions.ndjson")
	st, err := os.Stat(path)
	if err != nil {
		// 文件还没有或不可读：读数就是 0。绝不因为读数失败去建文件或目录。
		return 0
	}
	c.mu.Lock()
	if c.seen && st.Size() == c.size && st.ModTime().Equal(c.mod) {
		n := c.cached
		c.mu.Unlock()
		return n
	}
	c.mu.Unlock()

	n, err := countNewlines(path)
	if err != nil {
		// 只读面不因为文件读失败就报错：保留上一次的读数比报 0 更不容易误导运维。
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.cached
	}
	c.mu.Lock()
	c.seen, c.size, c.mod, c.cached = true, st.Size(), st.ModTime(), n
	c.mu.Unlock()
	return n
}

// Turns 返回回合账本的有效条目数；未注入时返回 0。
func (c *Counters) Turns() int64 {
	if c == nil || c.turns == nil {
		return 0
	}
	return c.turns()
}

// countNewlines 数文件里的换行符个数（= 完整记录数）。
func countNewlines(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() {
		// best-effort: 只读句柄关闭失败不影响读数
		_ = f.Close()
	}()
	br := bufio.NewReaderSize(f, 64*1024)
	buf := make([]byte, 32*1024)
	n := 0
	for {
		k, err := br.Read(buf)
		for _, b := range buf[:k] {
			if b == '\n' {
				n++
			}
		}
		if errors.Is(err, io.EOF) {
			return n, nil
		}
		if err != nil {
			return 0, err
		}
	}
}
