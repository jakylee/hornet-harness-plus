// Package eventchain 实现会话事件序列的**链代数**（《权威方案》§4.1、§13.1）：
// `seq` 单调 + `epoch` 世代 + `prev_hash` 轻量链。
//
// 职责边界：
//   - 只认链节（`seq/epoch/prev_hash/hash`），不认识事件类型、载荷与场景字段；
//   - 判定顺序固定为「seq 连续 → epoch 不回退 → prev_hash 相接」，顺序本身是
//     A/B 共享契约（同一份输入在两侧必得同一个断点与同一个 `break` 类别）；
//   - 只做**追加期**判定与**回放期**整链校验，不做持久化、不加锁、不重算事件哈希
//     （事件哈希由 `factlayers.Event.Hash` 等记录层给出，本包把它当数据）。
//
// `epoch` 的语义（§13.1「`seq` 单调 + `epoch` 世代」）：
//   - 递增合法，表示 Hub 重启开新世代，`Report.EpochChanged=true`，调用方据此落
//     `session/epoch_changed` 审计并通知 Node 丢弃预览态拉快照；
//   - **`seq` 跨世代仍单调**（不因开新 epoch 从 1 重启），否则追赶用的
//     `snapshot {seq, state_hash}` 无法定位缺口，`SESSION_SEQ_GAP` 会误报；
//   - 回退一律拒绝。
//
// 缺口读数 `SESSION_SEQ_GAP` 与追加期拒绝码 `FACT_CHAIN_BREAK` 的分工：前者是
// Node 侧读链发现缺口后要求快照追赶的**读侧**码（P5.3 落），后者是 Hub 侧写者
// 试图写入不连续事件的**写侧**拒绝码（本包）。二者不互相替代。
package eventchain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// 判定码；链断裂与请求非法各一个，不按断点类型分裂错误码（断点类型走
// `Report.Break` 分类，避免同一条件在向量里出现两个码）。
const (
	CodeChainBreak = "FACT_CHAIN_BREAK"
	CodeBadRequest = "PROTO_BAD_REQUEST"
)

// 断点类别：追加/校验失败时给出**哪一条规则**被破，供审计与诊断定位。
const (
	BreakNone         = ""
	BreakSeqGap       = "seq_gap"
	BreakPrevHash     = "prev_hash"
	BreakEpochRegress = "epoch_regress"
)

// GenesisDigest 是空链的 `prev_hash`：只有域标签参与，不追加 JCS 体。
//
// 写成 `JCS(null)` 会多出 `null` 四个字节，A/B 两侧摘要会同时错位
// （P5.1 实测踩过），因此这里显式只用标签。
func GenesisDigest() string {
	sum := sha256.Sum256([]byte("hbs/8|event|genesis"))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Link 是一条链节：记录层把事件投影到这五个字段后交给本包。
type Link struct {
	Seq      uint64
	Epoch    uint64
	PrevHash string
	Hash     string
}

// Head 是链头视图；`Empty` 为真时 `Hash` 取空链头摘要、`Seq` 无意义。
type Head struct {
	Seq   uint64
	Epoch uint64
	Hash  string
	Empty bool
}

// EmptyHead 返回空链视图。
func EmptyHead() Head { return Head{Hash: GenesisDigest(), Empty: true} }

// Next 返回下一条应有的 `seq`：空链为 1，否则链尾 +1（跨 epoch 仍连续）。
func (h Head) Next() uint64 {
	if h.Empty {
		return 1
	}
	return h.Seq + 1
}

// Report 是一次追加或校验的判定结果：失败时 `Break/AtSeq/ExpectedSeq` 说明断点。
type Report struct {
	EpochChanged bool   `json:"epoch_changed"`
	Break        string `json:"break"`
	AtSeq        uint64 `json:"at_seq,omitempty"`
	ExpectedSeq  uint64 `json:"expected_seq,omitempty"`
}

// Error 是带判定码与断点分类的拒绝。
type Error struct {
	Code   string
	Break  string
	AtSeq  uint64
	Detail string
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

func errf(code, brk string, at uint64, format string, args ...any) *Error {
	return &Error{Code: code, Break: brk, AtSeq: at, Detail: fmt.Sprintf(format, args...)}
}

// CodeOf 取错误里的判定码；非本包错误返回空串。
func CodeOf(err error) string {
	if e, ok := err.(*Error); ok {
		return e.Code
	}
	return ""
}

// BreakOf 取错误里的断点类别；非本包错误或非链断裂返回空串。
func BreakOf(err error) string {
	if e, ok := err.(*Error); ok {
		return e.Break
	}
	return ""
}

// Append 把一条链节接到链头之后，返回新链头与判定报告。
//
// 判定顺序（契约，A/B 共有）：`seq` 连续 → `epoch` 不回退 → `prev_hash` 相接。
// 按此顺序，缺口与「哈希不符」同时出现时先报缺口——缺口更贴近根因
// （哈希不符常常是缺口的下游表现）。
func Append(head Head, next Link) (Head, Report, error) {
	if next.Hash == "" {
		return head, Report{Break: BreakNone}, errf(CodeBadRequest, BreakNone, next.Seq, "链节缺 hash")
	}
	if head.Empty {
		if next.Seq != 1 {
			return head, Report{Break: BreakSeqGap, AtSeq: next.Seq, ExpectedSeq: 1},
				errf(CodeChainBreak, BreakSeqGap, next.Seq, "空链首条 seq 必须为 1，实得 %d", next.Seq)
		}
		if next.PrevHash != GenesisDigest() {
			return head, Report{Break: BreakPrevHash, AtSeq: next.Seq, ExpectedSeq: 1},
				errf(CodeChainBreak, BreakPrevHash, next.Seq, "空链首条 prev_hash 必须为空链头摘要")
		}
		return Head{Seq: next.Seq, Epoch: next.Epoch, Hash: next.Hash}, Report{}, nil
	}
	if next.Seq != head.Seq+1 {
		return head, Report{Break: BreakSeqGap, AtSeq: next.Seq, ExpectedSeq: head.Seq + 1},
			errf(CodeChainBreak, BreakSeqGap, next.Seq, "seq 必须连续：期望 %d，实得 %d", head.Seq+1, next.Seq)
	}
	if next.Epoch < head.Epoch {
		return head, Report{Break: BreakEpochRegress, AtSeq: next.Seq, ExpectedSeq: head.Seq + 1},
			errf(CodeChainBreak, BreakEpochRegress, next.Seq, "epoch 不得回退：链头 %d，本条 %d", head.Epoch, next.Epoch)
	}
	if next.PrevHash != head.Hash {
		return head, Report{Break: BreakPrevHash, AtSeq: next.Seq, ExpectedSeq: head.Seq + 1},
			errf(CodeChainBreak, BreakPrevHash, next.Seq, "prev_hash 与链头摘要不一致")
	}
	return Head{Seq: next.Seq, Epoch: next.Epoch, Hash: next.Hash},
		Report{EpochChanged: next.Epoch > head.Epoch}, nil
}

// Verify 从空链起逐条复算给定链节序列，返回首个断点。
//
// 用途：重连追赶后校验对端补齐的尾部（P5.3）、以及验库内日志未被改序/改哈希。
// 只要某条的 `prev_hash` 不指向**前一条给出的哈希**，即在该条断开——篡改某条
// 记录的哈希不会「自证清白」，只会让下一条接不上。
func Verify(links []Link) (Report, error) {
	head := EmptyHead()
	var rep Report
	for _, l := range links {
		next, r, err := Append(head, l)
		rep.EpochChanged = rep.EpochChanged || r.EpochChanged
		if err != nil {
			if r.AtSeq == 0 {
				r.AtSeq = l.Seq
			}
			rep.Break, rep.AtSeq, rep.ExpectedSeq = r.Break, r.AtSeq, r.ExpectedSeq
			return rep, err
		}
		head = next
	}
	return rep, nil
}

// HeadOf 由链节序列推出链头；空序列返回空链头。供记录层避免重复实现「取链尾」。
func HeadOf(links []Link) Head {
	if len(links) == 0 {
		return EmptyHead()
	}
	last := links[len(links)-1]
	return Head{Seq: last.Seq, Epoch: last.Epoch, Hash: last.Hash}
}
