package streamfanout

// streamfanout 是「服务端处理过程流式扇出」的纯逻辑层（D-146，阶段 B）。
//
// 契约口径：本包**不改 hbs/8 字节面**——不新增消息名、不改帧头/信封/nonce/错误码。
// 分片元数据作为 `result` body 的可选正文扩展字段（同 P15.1 `effects_text` 的先例），
// 默认单帧 result 完全不受影响；只有 opt-in 的流式回合才带这些字段。
//
// 三件事在这里落地、且可被独立测试：
//  1. Split：把一次模型回复切成有序增量帧，每帧带累计摘要（拼错/换正文可检出）；
//  2. Assembler：客户端按序拼接，缺帧、乱序、重复、摘要不符都能检出；
//  3. GroupRegistry：按 sceneRef 分组管理订阅者，扇出只在本组内，并发不串组。

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"sync"
)

// Stream 字段在 `result` body 里的键名（正文扩展，非新消息名）。
const (
	FieldIndex = "chunk_index"       // 0-based 帧序号
	FieldTotal = "chunk_total"       // 总帧数（首帧即知，便于缺帧判定）
	FieldDelta = "text_delta"        // 本帧增量文本
	FieldCum   = "cumulative_digest" // 截至本帧的累计正文摘要
	FieldFinal = "final"             // 末帧标记
)

// Chunk 是一帧流式增量。
type Chunk struct {
	Index int    `json:"chunk_index"`
	Total int    `json:"chunk_total"`
	Delta string `json:"text_delta"`
	Cum   string `json:"cumulative_digest"`
	Final bool   `json:"final"`
}

// Body 把 Chunk 转成 `result` body 的可选扩展字段；调用方把它并入既有 ResultBody。
func (c Chunk) Body() map[string]any {
	return map[string]any{
		FieldIndex: c.Index, FieldTotal: c.Total, FieldDelta: c.Delta,
		FieldCum: c.Cum, FieldFinal: c.Final,
	}
}

// digest 是累计正文摘要：`sha256:` + hex，域标签隔离于 turn.Digest（不混用口径）。
func cumulative(textSoFar string) string {
	sum := sha256.Sum256([]byte("hbs/8|streamfanout|cum|" + textSoFar))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Single 把整段文本作为单帧（Total=1、Final=true）。
//
// 两个用途：空文本回合的完成帧；非流式回合在广播时的"一帧形态"——广播与流式是
// 两件独立的事，不开分片的场景也要能把一次处理扇出到同场景其它连接。
func Single(text string) Chunk {
	return Chunk{Index: 0, Total: 1, Delta: text, Cum: cumulative(text), Final: true}
}

// Split 把 text 切成最多 maxDelta 字符一帧的增量序列。
//
// maxDelta<=0 时用默认 64；空文本产出单帧（Delta 空、Final true）——"空回复"也是
// 一次合法处理，不能因为没内容就没有完成帧。每帧 Cum 是截至该帧的累计摘要，
// 客户端据此验证拼接结果没被换正文。
func Split(text string, maxDelta int) ([]Chunk, error) {
	if maxDelta <= 0 {
		maxDelta = 64
	}
	runes := []rune(text)
	if len(runes) == 0 {
		return []Chunk{Single("")}, nil
	}
	total := (len(runes) + maxDelta - 1) / maxDelta
	out := make([]Chunk, 0, total)
	soFar := make([]rune, 0, len(runes))
	for i := 0; i < len(runes); i += maxDelta {
		end := i + maxDelta
		if end > len(runes) {
			end = len(runes)
		}
		out = append(out, Chunk{Delta: string(runes[i:end])}) // 先存增量，下面回填序号/摘要
	}
	for i := range out {
		soFar = append(soFar, []rune(out[i].Delta)...)
		out[i].Index = i
		out[i].Total = total
		out[i].Cum = cumulative(string(soFar))
		out[i].Final = i == len(out)-1
	}
	return out, nil
}

// Truncate 把"只发出一部分"的流重排成一段**完整可收**的流：取前 n 帧，`Total` 改成 n，
// 末帧置 `Final`，正文即前 n 帧增量之和。
//
// 用在取消路径（A7）：取消时发起方只收到前 n 帧，旁观者若照原 `chunk_total` 收，
// 永远等不到末帧、最终按"结果被截断"收场——同一回合于是有了两种事实：
// 发起方"取消于第 n 帧"、旁观者"结果不完整"。改 `Total` 后旁观者按 n 帧收齐，
// 看到的就是发起方实际拿到的那一段。
//
// 只用既有字段改值，不新增键、不改语义：`front n` 帧的 `Index`/`Delta`/`Cum`
// 原样保留（前 n 帧的累计摘要与前 n 帧的拼接同源，截断不改变它们）；
// 只把 `chunk_total` 收敛到 n、并把原本不在末帧的第 n-1 帧置 `Final`。
//
// n<=0 返回 nil（一帧都没发出去，旁观者不该收到"空流"）；n 超界按 len 处理。
func Truncate(chunks []Chunk, n int) []Chunk {
	if n <= 0 || len(chunks) == 0 {
		return nil
	}
	if n > len(chunks) {
		n = len(chunks)
	}
	out := make([]Chunk, n)
	copy(out, chunks[:n])
	for i := range out {
		out[i].Total = n
		out[i].Final = i == n-1
	}
	return out
}

// ErrIncomplete / ErrOutOfOrder / ErrDuplicate / ErrDigestMismatch 是拼装的失败原因。
var (
	ErrIncomplete     = fmt.Errorf("streamfanout: 帧未收齐")
	ErrOutOfOrder     = fmt.Errorf("streamfanout: 帧序号越界")
	ErrDuplicate      = fmt.Errorf("streamfanout: 重复帧")
	ErrDigestMismatch = fmt.Errorf("streamfanout: 累计摘要不符")
	ErrNoFinal        = fmt.Errorf("streamfanout: 缺末帧标记")
)

// Assembler 按序收集增量帧并在收齐时给出完整正文。
//
// 零值可用（内部 map 惰性初始化）；非并发安全——归属单个回合、单客户端读循环。
type Assembler struct {
	total   int
	deltas  map[int]string
	cums    map[int]string
	finalAt int
	done    bool
}

// Add 收一帧。返回 (是否收齐, 错误)。
//
// 校验顺序：序号范围 → 重复 → total 一致 → 累计摘要 → 末帧标记 → 收齐判定。
// total 只在首帧确定后不可变，防止"先说 3 帧后说 2 帧"造成缺帧被掩盖。
func (a *Assembler) Add(c Chunk) (bool, error) {
	if a.deltas == nil {
		a.deltas = map[int]string{}
		a.cums = map[int]string{}
		a.finalAt = -1
	}
	if c.Index < 0 || c.Total <= 0 || c.Index >= c.Total {
		return false, ErrOutOfOrder
	}
	if a.total == 0 {
		a.total = c.Total
	} else if c.Total != a.total {
		return false, ErrOutOfOrder
	}
	if _, dup := a.deltas[c.Index]; dup {
		return false, ErrDuplicate
	}
	a.deltas[c.Index] = c.Delta
	a.cums[c.Index] = c.Cum
	if c.Final {
		if a.finalAt != -1 && a.finalAt != c.Index {
			return false, ErrNoFinal
		}
		a.finalAt = c.Index
	}
	// 累计摘要：按序号拼接到当前帧，必须与帧自带 Cum 一致。
	merged := ""
	for i := 0; i <= c.Index; i++ {
		d, ok := a.deltas[i]
		if !ok {
			return false, ErrIncomplete // 中间缺帧（乱序到达时尚不能验摘要）
		}
		merged += d
	}
	if a.cums[c.Index] != cumulative(merged) {
		return false, ErrDigestMismatch
	}
	if a.finalAt != a.total-1 {
		return false, nil // 末帧未到（或末帧不是最后一号）
	}
	if len(a.deltas) != a.total {
		return false, ErrIncomplete
	}
	a.done = true
	return true, nil
}

// Prefix 返回序号 0..i 的**连续前缀**正文；0..i 之间有缺帧时 ok=false。
//
// 用途：给端侧增量出口算"截至本帧的累计正文"（C2/D-191）。它只吐连续前缀，
// 不用拼接器里已有的非连续片段冒充全文——乱序到达时缺哪一段就报哪一段缺。
func (a *Assembler) Prefix(i int) (string, bool) {
	if i < 0 {
		return "", false
	}
	out := ""
	for k := 0; k <= i; k++ {
		d, ok := a.deltas[k]
		if !ok {
			return "", false
		}
		out += d
	}
	return out, true
}

// Text 返回拼接后的完整正文（仅在 Add 返回收齐后有效）。
func (a *Assembler) Text() string {
	keys := make([]int, 0, len(a.deltas))
	for k := range a.deltas {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	out := ""
	for _, k := range keys {
		out += a.deltas[k]
	}
	return out
}

// ── 订阅组：按场景扇出，并发不串组 ──

// TurnRef 是一次扇出的回合上下文：订阅者把一帧增量还原成完整 `result` body 所需的
// 最小信息。Text 是"截至本帧的累计正文"，由 FanoutTurn 逐帧回填，调用方传空即可。
type TurnRef struct {
	IntentID  string
	TurnID    string
	SessionID string
	Text      string
}

// Subscriber 是一个订阅者；Send 由调用方绑定具体连接（turnLoop.sendBroadcast）。
//
// SendTurn 非 nil 时优先用它：广播一帧 `result` 需要回合上下文（intent/turn/来源会话），
// 只给 Chunk 还原不出合法 body。两者都留，是因为纯逻辑层的扇出（无回合概念的场景）
// 只需要 Send。
type Subscriber struct {
	ID       string
	Send     func(chunk Chunk) error
	SendTurn func(ref TurnRef, chunk Chunk) error
}

// GroupRegistry 按 sceneRef 管理订阅者。所有操作都带锁，并发安全。
type GroupRegistry struct {
	mu     sync.RWMutex
	groups map[string]map[string]Subscriber
}

// NewGroupRegistry 构造空注册表。
func NewGroupRegistry() *GroupRegistry {
	return &GroupRegistry{groups: map[string]map[string]Subscriber{}}
}

// Subscribe 加入场景组；同 ID 重复订阅按覆盖处理（重连用新连接替换旧连接）。
func (g *GroupRegistry) Subscribe(sceneRef string, s Subscriber) error {
	if sceneRef == "" || s.ID == "" || (s.Send == nil && s.SendTurn == nil) {
		return fmt.Errorf("streamfanout: 订阅参数不完整")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.groups[sceneRef] == nil {
		g.groups[sceneRef] = map[string]Subscriber{}
	}
	g.groups[sceneRef][s.ID] = s
	return nil
}

// Unsubscribe 离开场景组。
func (g *GroupRegistry) Unsubscribe(sceneRef, id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if m := g.groups[sceneRef]; m != nil {
		delete(m, id)
		if len(m) == 0 {
			delete(g.groups, sceneRef)
		}
	}
}

// Members 返回组内订阅者快照（按 ID 排序，便于复现测试）。
func (g *GroupRegistry) Members(sceneRef string) []Subscriber {
	g.mu.RLock()
	defer g.mu.RUnlock()
	m := g.groups[sceneRef]
	out := make([]Subscriber, 0, len(m))
	for _, s := range m {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Fanout 把一组帧发给场景组内所有订阅者（不带回合上下文，走 Send）。
//
// 组快照在锁内取、发送在锁外做——一个慢订阅者不阻塞其他组的扇出；
// 发送失败不影响其他订阅者，错误逐个返回供调用方落降级事件。
func (g *GroupRegistry) Fanout(sceneRef string, chunks []Chunk) map[string]error {
	return g.FanoutTurn(sceneRef, "", TurnRef{}, chunks)
}

// FanoutTurn 把一次回合的分片按序发到场景组内，跳过 exclude（来源连接自己按权威序直发，
// 不在扇出里重复收一份）。
//
// 每帧的 ref.Text 是**截至本帧**的累计正文，与帧自带 Cum 同源同序；订阅者据此还原出
// 与非广播 `result` 完全同形的 body。帧间顺序由每个订阅者自己的发送锁保证，
// 因此同一条连接上不会出现"两帧交错"。
//
// 返回失败订阅者的首错。慢订阅者由订阅者侧写预算兜底（Hub 侧 2s），失败即被摘除；
// 本函数不重试、不阻塞等它——一个卡死的连接不该拖住整场景的扇出。
func (g *GroupRegistry) FanoutTurn(sceneRef, exclude string, ref TurnRef, chunks []Chunk) map[string]error {
	return g.FanoutTurnSkip(sceneRef, exclude, nil, ref, chunks)
}

// FanoutTurnSkip 同 FanoutTurn，但按 `skip` 把指定连接剔除出投递目标。
//
// 过滤放在扇出这一层而不是订阅表：过滤是**逐回合**的结论（同一连接在别的回合可能有
// 效），改订阅表会把"这一回合不发给它"写成"它不在组里"，然后被投递事实的计数口径
// 误读。`skip` 为 nil 即旧行为，不建临时集合。
func (g *GroupRegistry) FanoutTurnSkip(sceneRef, exclude string, skip map[string]bool, ref TurnRef, chunks []Chunk) map[string]error {
	members := g.Members(sceneRef)
	errs := map[string]error{}
	for _, s := range members {
		if exclude != "" && s.ID == exclude {
			continue
		}
		if skip != nil && skip[s.ID] {
			continue
		}
		soFar := ""
		for _, c := range chunks {
			soFar += c.Delta
			fr := ref
			fr.Text = soFar
			var err error
			if s.SendTurn != nil {
				err = s.SendTurn(fr, c)
			} else {
				err = s.Send(c)
			}
			if err != nil {
				errs[s.ID] = err
				break
			}
		}
	}
	return errs
}

// GroupSize 返回组大小（供门禁断言扇出范围）。
func (g *GroupRegistry) GroupSize(sceneRef string) int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.groups[sceneRef])
}

// FanoutAsync 是 A3（D-188）的入口：**并发**向每个目标发送，且**不等待**完成就返回。
//
// 与 FanoutTurnSkip 的差别只有两处，都是"谁在等"的问题：
//   - 每个订阅者一条 worker，各自按序写自己的连接：发起方等待的从
//     "所有订阅者之和"（最坏 N×M×2s）降为"最长的那一个"（M×2s），且发起方连这一步也不等；
//   - 返回的通道在**全部 worker 结束后**给出失败集合（缓冲 1，先写后关），
//     调用方据此落投递事实与摘除——事实因此仍只一条，只是落点从"发送者栈上"移到"watch 协程里"。
//
// 队列边界：每个 worker 的待发量就是本次 `chunks` 的长度（有界、随回合结束即释放），
// 不存在跨回合堆积；订阅者数由 `GroupSize` 天然限界（无上限接受新订阅是另一件事，见 `Q-P19-5`）。
//
// 顺序保证：同一订阅者的帧仍由它自己的 worker 串行写出，`SendTurn` 的
// 累计正文（`ref.Text`）与 `chunk.Cum` 同源同序；跨订阅者之间没有顺序要求。
func (g *GroupRegistry) FanoutAsync(sceneRef, exclude string, skip map[string]bool, ref TurnRef, chunks []Chunk) <-chan map[string]error {
	members := g.Members(sceneRef)
	out := make(chan map[string]error, 1)
	var wg sync.WaitGroup
	var mu sync.Mutex
	errs := map[string]error{}
	for _, s := range members {
		if exclude != "" && s.ID == exclude {
			continue
		}
		if skip != nil && skip[s.ID] {
			continue
		}
		wg.Add(1)
		go func(s Subscriber) {
			defer wg.Done()
			soFar := ""
			var err error
			for _, c := range chunks {
				soFar += c.Delta
				fr := ref
				fr.Text = soFar
				if s.SendTurn != nil {
					err = s.SendTurn(fr, c)
				} else {
					err = s.Send(c)
				}
				if err != nil {
					mu.Lock()
					errs[s.ID] = err
					mu.Unlock()
					break
				}
			}
		}(s)
	}
	go func() {
		wg.Wait()
		out <- errs
		close(out)
	}()
	return out
}
