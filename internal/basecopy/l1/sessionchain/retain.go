// 本文件是**保留段历史工装**，不是正确性机制（`v0.2.003`/`D-229`，《权威方案》§6.5.1.1）。
//
// `hbs/8` 曾把最近若干格 `result` 帧的原始字节留在内存，供续连补尾；该机制已删除：
// 续连缺口一律退全握手 → 端侧重发 intent → 未结算则重跑该回合 → 整批从 `chunk_index 0`
// 重发。保留段不参与上述任何判定，生产路径无人读取 `Links`/`Replay`。
//
// 文件保留的原因只有两个：① `Retainer` 的语义仍可作将来帧级快照的对照工装；
// ② 历史向量/测试仍引用其容量与连续性口径。下列四条是**历史口径，不是现行承诺**：
//  1. 只存 `result` 帧；2. 存原始字节（逐字重传）；3. 跨代不可补尾；4. 容量是实现参数。
//
// 任何新代码都不得把本文件当作续连正确性的依据；重新引入补尾须先升 `hbs/9`。
package sessionchain

import (
	"fmt"
	"sync"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/eventchain"
)

// RetainCapacity 是历史保留段工装的容量默认值（**非契约值**，现已不参与续连判定）。
// 保留它只为历史向量与对照测试；生产路径不再据此决定"能不能补尾"。
const RetainCapacity = 128

// Retained 是一格可重发的 `result` 帧。
type Retained struct {
	// Seq 是这格的帧序号（网格号）。
	Seq uint32
	// KID 是它被封所用密钥代次：跨代即不可重发。
	KID uint32
	// Raw 是**原始帧字节**（含帧头与 AEAD 标签），重发时逐字写出。
	Raw []byte
	// Hash 是该帧载荷摘要，也就是链上这一格的摘要。
	Hash string
	// Prev 是上一格摘要；保留段被截断后仍要记得被丢那一格的摘要，
	// 否则补尾首条接不上对端链头。
	Prev string
}

// Retainer 是历史保留段工装：按 `seq` 递增登记，超出容量从最旧丢。
//
// 当前生产路径不创建、不读取它（D-229）。内部锁保留仅为历史调用方与测试可用。
type Retainer struct {
	mu    sync.Mutex
	cap   int
	trim  string
	items []Retained
}

// NewRetainer 建一个保留段；`capacity <= 0` 取 `RetainCapacity`。
func NewRetainer(capacity int) *Retainer {
	if capacity <= 0 {
		capacity = RetainCapacity
	}
	return &Retainer{cap: capacity, trim: eventchain.GenesisDigest()}
}

// Put 登记一格。
//
// 只接受**严格递增**的 `seq`：同一格被登记两次（重发路径）不重复占位，
// 倒退的登记直接忽略——链本身就不允许倒退，保留段不该比链更宽松。
func (r *Retainer) Put(seq uint32, kid uint32, raw []byte, hash string) {
	if r == nil || seq == 0 || hash == "" || len(raw) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	prev := r.trim
	if n := len(r.items); n > 0 {
		last := r.items[n-1]
		if seq <= last.Seq {
			return
		}
		prev = last.Hash
	}
	r.items = append(r.items, Retained{Seq: seq, KID: kid, Raw: raw, Hash: hash, Prev: prev})
	if len(r.items) > r.cap {
		// 丢掉最旧一格，但记住它的摘要：它是新的最旧一格的 `Prev`。
		r.trim = r.items[0].Hash
		r.items = r.items[1:]
	}
}

// Links 取出 `seq > after` 的链节（历史工装接口；现行续连路径不调用）。
//
// `epoch` 由调用方（会话代次）填：`eventchain.Append` 要求链节代次不得回退。
// `acceptKid` 判"这一代密钥现在还能不能用"——跨代即无法解密，宁可不补。
func (r *Retainer) Links(after uint32, epoch uint64, acceptKid func(uint32) bool) ([]eventchain.Link, error) {
	if r == nil {
		return nil, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// 连续性守卫：`after` 之后的第一格必须是 `after+1`。
	//
	// 少了这条，"保留段被截断"会退化成一个**看似能补、实际断链**的尾：第 2 格已被丢掉，
	// 从第 1 格之后取出的却是 3、4，对端折链时 `Prev` 对不上，而 Hub 侧的判定与日志全绿。
	// 判不上就返回错误，让调用方走全握手——这是 §13.1 的退化路径，不是异常。
	if first := r.firstAfterLocked(after); first != 0 && first != after+1 {
		return nil, fmt.Errorf("sessionchain: 保留段不连续（对端 %d 之后应为 %d，实际最旧 %d），不可补尾",
			after, after+1, first)
	}
	out := make([]eventchain.Link, 0, len(r.items))
	var kid uint32
	have := false
	for _, it := range r.items {
		if it.Seq <= after {
			continue
		}
		if !have {
			kid, have = it.KID, true
			if acceptKid != nil && !acceptKid(kid) {
				return nil, fmt.Errorf("sessionchain: 保留段所用密钥代次 kid=%d 已不在双窗口内，不可补尾", kid)
			}
		} else if it.KID != kid {
			return nil, fmt.Errorf("sessionchain: 保留段跨代次（kid %d → %d），不可补尾", kid, it.KID)
		}
		out = append(out, eventchain.Link{
			Seq: uint64(it.Seq), Epoch: epoch, PrevHash: it.Prev, Hash: it.Hash,
		})
	}
	return out, nil
}

// Replay 取出 `seq > after` 的原始帧（历史工装接口；现行续连路径不调用）。
func (r *Retainer) Replay(after uint32) []Retained {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// 与 `Links` 同一条连续性守卫：不连续就不发，避免"发出去一串接不上的尾"。
	// 这里返回空而不是错误——调用方只按 `Links` 的判定决定发不发，`Replay` 只负责取字节。
	if first := r.firstAfterLocked(after); first != 0 && first != after+1 {
		return nil
	}
	out := make([]Retained, 0, len(r.items))
	for _, it := range r.items {
		if it.Seq > after {
			out = append(out, it)
		}
	}
	return out
}

// firstAfterLocked 返回 `after` 之后最旧一格的 `seq`；没有这样的格返回 0。
//
// 只在已持锁的路径里调用（`Links`/`Replay` 各自持锁），不再嵌套加锁。
func (r *Retainer) firstAfterLocked(after uint32) uint32 {
	for _, it := range r.items {
		if it.Seq > after {
			return it.Seq
		}
	}
	return 0
}

// Len 返回当前保留的格数（观测用）。
func (r *Retainer) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.items)
}
