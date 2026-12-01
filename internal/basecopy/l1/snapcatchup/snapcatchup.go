// Package snapcatchup 实现 P5.3 的**读侧**快照追赶（《权威方案》§13.1）：
// `snapshot {seq, state_hash}` → 补尾部；`SESSION_SEQ_GAP` 强制快照。
//
// 三条边界：
//   - 本包只判定"该怎么追"，不写链、不加锁、不落审计；写侧仍是 Hub 单写（P5.2）。
//   - 追赶结果必须能被**独立复算**：状态摘要按事件哈希逐条折叠得到，不拿链头
//     摘要当状态摘要——否则"零丢"就成了同义反复（两边都比同一个值）。
//   - 快照只是**起点**，不是终点：从快照点继续折叠到链头，终点摘要必须等于 Hub
//     声明的链头状态摘要，否则快照本身不可信。
//
// 状态摘要口径（本包定义，A/B 双侧同源）：
//
//	genesis_state = SHA256("hbs/8|sync|state|genesis")     // 只有域标签，不加 JCS 体
//	fold(prev,seq,hash) = SHA256("hbs/8|sync|state|" ‖ JCS({acc: prev, seq, hash}))
//
// 折叠**含 seq**：同一批事件被换序、被复制到别的位置，摘要都会不同。若只折叠哈希
// 而不含位置，把一条事件挪到链尾仍然"状态一致"，追赶就查不出重复应用。
//
// 判定顺序（契约，A/B 共有）——顺序本身就是"先看代际、再看窗口、最后才补尾部"：
//  1. `epoch` 不一致 → 丢弃预览态、拉快照（`SESSION_EPOCH_CHANGED`）；
//  2. 本地 `last_seq` 超前于 Hub → 分叉，拉快照（`SESSION_STATE_FORK`）；
//  3. 缺口超出保留窗口 → 拉快照（`SESSION_SEQ_GAP`）；
//  4. 同 `seq` 但状态摘要不同 → 本地态不可信，拉快照（`SESSION_STATE_MISMATCH`）；
//  5. 否则按 `last_seq` 补尾部，任一处接不上即回退到快照（`SESSION_CATCHUP_BROKEN`）。
//
// 第 1 步先于第 3 步：代际不同意味着"整条链的密钥与内存态都换了"，此时缺口大小
// 没有意义，先换态再谈补几条。
package snapcatchup

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/eventchain"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// 判定码。`SESSION_SEQ_GAP` 与 `SESSION_EPOCH_CHANGED` 是 §13.1 已点名的读侧码；
// 其余是本包新增的读侧码（不进 §14.3 协议错误码表，不动 `hbs/8` 字节）。
const (
	CodeOK             = "OK"
	CodeSeqGap         = "SESSION_SEQ_GAP"
	CodeEpochChanged   = "SESSION_EPOCH_CHANGED"
	CodeCatchupBroken  = "SESSION_CATCHUP_BROKEN"
	CodeStateFork      = "SESSION_STATE_FORK"
	CodeStateMismatch  = "SESSION_STATE_MISMATCH"
	CodeCatchupFailed  = "SESSION_CATCHUP_FAILED"
	CodeConfigInvalid  = "CONFIG_INVALID"
	CodeBadRequest     = "PROTO_BAD_REQUEST"
	SnapshotAuditEpoch = "session/epoch_changed"
)

// 追赶路径。
const (
	ViaNone     = "none"
	ViaTail     = "tail"
	ViaSnapshot = "snapshot"
)

// 保留窗口默认值（§13.1：默认 10k 事件 / 24h，场景包可收紧，不可放宽）。
const DefaultWindow = 10000

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Error 是带判定码的拒绝；调用方按码判定，不看文案。
type Error struct {
	Code   string
	Detail string
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

func errf(code, format string, args ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// CodeOf 取错误里的判定码；非本包错误返回空串。
func CodeOf(err error) string {
	if e, ok := err.(*Error); ok {
		return e.Code
	}
	return ""
}

// Node 是 Node 侧（读侧）当前的会话视图。
//
// `LastHash` 是本地链头摘要，作为补尾部时的**锚点**：只靠 `last_seq` 补，
// 补回来的是"另一条链的同位置事件"也看不出来。
type Node struct {
	SessionID  string `json:"session_id"`
	Epoch      uint64 `json:"epoch"`
	LastSeq    uint64 `json:"last_seq"`
	LastHash   string `json:"last_hash"`
	StateHash  string `json:"state_hash"`
	HasPreview bool   `json:"has_preview"`
}

// Snapshot 是 `snapshot {seq, state_hash}`（§13.1）加链头摘要。
//
// `Hash` 不是 §13.1 明文要求的字段，但它是"从快照点继续折叠"的锚点：
// 没有它，快照点之后的第一条事件无法验证 `prev_hash`。
type Snapshot struct {
	Seq       uint64 `json:"seq"`
	Epoch     uint64 `json:"epoch"`
	Hash      string `json:"hash"`
	StateHash string `json:"state_hash"`
}

// Hub 是 Hub 侧（写侧）链头与可选快照。
type Hub struct {
	Epoch     uint64    `json:"epoch"`
	HeadSeq   uint64    `json:"head_seq"`
	HeadHash  string    `json:"head_hash"`
	StateHash string    `json:"state_hash"`
	Window    int       `json:"window,omitempty"`
	Snapshot  *Snapshot `json:"snapshot,omitempty"`
}

// Input 是一次追赶判定所需的全部事实。
type Input struct {
	Node Node
	Hub  Hub
	// Tail 是 Hub 声明的尾部事件（`seq > Node.LastSeq` 或 `seq > Snapshot.Seq`）；
	// 本包只按 `seq` 取用，不做网络请求。
	Tail []eventchain.Link
}

// Result 是追赶判定结果。`Code == OK` 表示无需换态；其余码表示走了快照路径。
type Result struct {
	Code string `json:"code"`
	Via  string `json:"via"`
	// Applied 是本次实际应用的事件条数（快照路径下只算快照点之后的尾部）。
	Applied int `json:"applied"`
	// FromSeq 是追赶起点（尾部路径为 Node.LastSeq，快照路径为快照点）。
	FromSeq uint64 `json:"from_seq"`
	// LastSeq 是追赶后的本地链头位置；成功时必等于 Hub.HeadSeq。
	LastSeq uint64 `json:"last_seq"`
	// StateHash 是追赶后的本地状态摘要；成功时必等于 Hub.StateHash。
	StateHash string `json:"state_hash"`
	// PreviewDiscarded 表示预览态被丢弃（只发生在换态路径上）。
	PreviewDiscarded bool `json:"preview_discarded"`
	// EpochChanged 表示跨了代际。
	EpochChanged bool `json:"epoch_changed"`
	// Audit 是需要落的审计事件类型（按序）；本包不落盘，由调用方接线。
	Audit []string `json:"audit,omitempty"`
}

// GenesisState 是空链的状态摘要：只有域标签参与，不追加 JCS 体。
//
// 与空链头摘要同一个理由（P5.1 踩过）：写成 `JCS(null)` 会多出 4 个字节，
// A/B 两侧会同时错位。
func GenesisState() string {
	sum := sha256.Sum256([]byte("hbs/8|sync|state|genesis"))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Fold 把一条事件折进状态摘要：`seq` 参与，保证"换序/重复应用"也能被查出。
func Fold(prev string, seq uint64, hash string) string {
	body, err := jcs.Canonicalize(map[string]any{
		"acc":  prev,
		"seq":  float64(seq),
		"hash": hash,
	})
	if err != nil {
		return ""
	}
	h := sha256.New()
	h.Write([]byte("hbs/8|sync|state|"))
	h.Write(body)
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// FoldFrom 从给定锚点起逐条校验链节并把状态折进去，返回折叠后的状态摘要。
//
// 链节校验交给 `eventchain`（同一条件只有一份实现）；本函数只做折叠。
// 尾部必须**恰好接在锚点之后**：多给一条、少给一条都算接不上。
func FoldFrom(state string, anchor eventchain.Head, links []eventchain.Link) (string, error) {
	head := anchor
	acc := state
	for _, l := range links {
		next, _, err := eventchain.Append(head, l)
		if err != nil {
			return "", err
		}
		acc = Fold(acc, l.Seq, l.Hash)
		if acc == "" {
			return "", errf(CodeCatchupFailed, "状态折叠失败（seq=%d）", l.Seq)
		}
		head = next
	}
	return acc, nil
}

// Resolve 判定追赶路径。
//
// 返回值里 `Code != OK` 表示**换了态**（走快照），不是失败；真正的失败（快照缺失、
// 快照自身不可验证）同时返回非 nil 的 `*Error`，此时 Result.Code 给出失败码。
func Resolve(in Input) (Result, error) {
	if err := validate(in); err != nil {
		return Result{Code: CodeOf(err)}, err
	}
	hub := in.Hub
	window := hub.Window
	if window == 0 {
		window = DefaultWindow
	}

	switch {
	case in.Node.Epoch != hub.Epoch:
		return viaSnapshot(in, CodeEpochChanged, fmt.Sprintf("epoch %d → %d", in.Node.Epoch, hub.Epoch))
	case in.Node.LastSeq > hub.HeadSeq:
		return viaSnapshot(in, CodeStateFork, fmt.Sprintf("本地 last_seq=%d 超前于 Hub head_seq=%d", in.Node.LastSeq, hub.HeadSeq))
	case hub.HeadSeq > in.Node.LastSeq && hub.HeadSeq-in.Node.LastSeq > uint64(window):
		return viaSnapshot(in, CodeSeqGap, fmt.Sprintf("缺口 %d 条超出保留窗口 %d", hub.HeadSeq-in.Node.LastSeq, window))
	case in.Node.LastSeq == hub.HeadSeq:
		if in.Node.StateHash == hub.StateHash {
			return Result{Code: CodeOK, Via: ViaNone, FromSeq: in.Node.LastSeq, LastSeq: hub.HeadSeq,
				StateHash: in.Node.StateHash}, nil
		}
		return viaSnapshot(in, CodeStateMismatch, "同 seq 但状态摘要不同")
	}

	links := tailAfter(in.Tail, in.Node.LastSeq)
	if len(links) != int(hub.HeadSeq-in.Node.LastSeq) {
		return viaSnapshot(in, CodeCatchupBroken,
			fmt.Sprintf("尾部条数不符：需要 %d，实得 %d", hub.HeadSeq-in.Node.LastSeq, len(links)))
	}
	anchor := eventchain.Head{Seq: in.Node.LastSeq, Epoch: in.Node.Epoch, Hash: in.Node.LastHash}
	if in.Node.LastSeq == 0 {
		anchor = eventchain.EmptyHead()
	}
	state, err := FoldFrom(in.Node.StateHash, anchor, links)
	if err != nil {
		return viaSnapshot(in, CodeCatchupBroken, "尾部接不上："+err.Error())
	}
	if state != hub.StateHash {
		return viaSnapshot(in, CodeStateMismatch, "补完尾部后状态摘要与 Hub 不一致")
	}
	return Result{
		Code: CodeOK, Via: ViaTail, Applied: len(links),
		FromSeq: in.Node.LastSeq, LastSeq: hub.HeadSeq, StateHash: state,
	}, nil
}

// viaSnapshot 走快照路径：从快照点折叠到链头，终点必须等于 Hub 声明的状态摘要。
func viaSnapshot(in Input, reason, detail string) (Result, error) {
	hub := in.Hub
	snap := hub.Snapshot
	fail := func(format string, args ...any) (Result, error) {
		err := errf(CodeCatchupFailed, format, args...)
		return Result{Code: CodeCatchupFailed, Via: ViaSnapshot, PreviewDiscarded: in.Node.HasPreview,
			EpochChanged: in.Node.Epoch != hub.Epoch, Audit: auditOf(in)}, err
	}
	if snap == nil {
		return fail("%s，且 Hub 未提供快照", detail)
	}
	if snap.Seq > hub.HeadSeq {
		return fail("快照点 seq=%d 超前于 Hub head_seq=%d", snap.Seq, hub.HeadSeq)
	}
	if snap.Epoch > hub.Epoch {
		return fail("快照代际 %d 超前于 Hub 代际 %d", snap.Epoch, hub.Epoch)
	}

	links := tailAfter(in.Tail, snap.Seq)
	if len(links) != int(hub.HeadSeq-snap.Seq) {
		return fail("快照点之后的尾部条数不符：需要 %d，实得 %d", hub.HeadSeq-snap.Seq, len(links))
	}
	anchor := eventchain.Head{Seq: snap.Seq, Epoch: snap.Epoch, Hash: snap.Hash}
	if snap.Seq == 0 {
		anchor = eventchain.EmptyHead()
	}
	state, err := FoldFrom(snap.StateHash, anchor, links)
	if err != nil {
		return fail("快照之后接不上：%v", err)
	}
	if state != hub.StateHash {
		// 快照本身不可信：从它折出来的终点与 Hub 声明不符。
		err := errf(CodeStateMismatch, "从快照点折叠得到的状态摘要与 Hub 不一致")
		return Result{Code: CodeStateMismatch, Via: ViaSnapshot, Applied: len(links), FromSeq: snap.Seq,
			LastSeq: hub.HeadSeq, StateHash: state, PreviewDiscarded: in.Node.HasPreview,
			EpochChanged: in.Node.Epoch != hub.Epoch, Audit: auditOf(in)}, err
	}
	return Result{
		Code: reason, Via: ViaSnapshot, Applied: len(links), FromSeq: snap.Seq,
		LastSeq: hub.HeadSeq, StateHash: state,
		PreviewDiscarded: in.Node.HasPreview, EpochChanged: in.Node.Epoch != hub.Epoch,
		Audit: auditOf(in),
	}, nil
}

// auditOf 给出换态时必须落的审计：只有跨代际落 `session/epoch_changed`；
// 缺口、分叉、摘要不符**不是会话生命周期事件**，不借用 `session/*` 的名字。
func auditOf(in Input) []string {
	if in.Node.Epoch != in.Hub.Epoch {
		return []string{SnapshotAuditEpoch}
	}
	return nil
}

func tailAfter(tail []eventchain.Link, seq uint64) []eventchain.Link {
	out := make([]eventchain.Link, 0, len(tail))
	for _, l := range tail {
		if l.Seq > seq {
			out = append(out, l)
		}
	}
	return out
}

func validate(in Input) error {
	node, hub := in.Node, in.Hub
	if strings.TrimSpace(node.SessionID) == "" {
		return errf(CodeConfigInvalid, "会话 id 不能为空")
	}
	if hub.Window < 0 {
		return errf(CodeConfigInvalid, "保留窗口不得为负（%d）", hub.Window)
	}
	if hub.Window > DefaultWindow {
		// §13.1：场景包可收紧，不可放宽；放宽即配置错。
		return errf(CodeConfigInvalid, "保留窗口 %d 超过默认上限 %d（只能收紧）", hub.Window, DefaultWindow)
	}
	if node.LastSeq == 0 {
		if node.LastHash != eventchain.GenesisDigest() {
			return errf(CodeConfigInvalid, "空链的 last_hash 必须是空链头摘要")
		}
		if node.StateHash != GenesisState() {
			return errf(CodeConfigInvalid, "空链的 state_hash 必须是空状态摘要")
		}
	} else {
		if !digestPattern.MatchString(node.LastHash) {
			return errf(CodeConfigInvalid, "last_hash 必须是 sha256: 摘要，实得 %q", node.LastHash)
		}
		if !digestPattern.MatchString(node.StateHash) {
			return errf(CodeConfigInvalid, "state_hash 必须是 sha256: 摘要，实得 %q", node.StateHash)
		}
	}
	if !digestPattern.MatchString(hub.HeadHash) || !digestPattern.MatchString(hub.StateHash) {
		return errf(CodeConfigInvalid, "Hub 链头摘要/状态摘要格式非法")
	}
	if hub.HeadSeq == 0 && hub.HeadHash != eventchain.GenesisDigest() {
		return errf(CodeConfigInvalid, "Hub 空链的 head_hash 必须是空链头摘要")
	}
	if s := hub.Snapshot; s != nil {
		if !digestPattern.MatchString(s.Hash) || !digestPattern.MatchString(s.StateHash) {
			return errf(CodeConfigInvalid, "快照的 hash/state_hash 格式非法")
		}
	}
	return nil
}
