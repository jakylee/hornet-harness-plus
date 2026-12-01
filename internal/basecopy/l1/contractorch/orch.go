// Package contractorch 是握手后契约自洽的编排层（《权威方案》§7.1、§7.2、§7.7，P2.1）。
//
// 它把三件已存在的判定串起来，并补上两处此前只在散文里的事实：
//   - 五步 `open → offer → plan → ack → ready` 的**顺序**与字段校验（`contractexchange`）；
//   - 状态迁移（`contractfsm`）；
//   - 目录条目分批走 blob 通道（256KB 片 + 片摘要 + 重装校验）；
//   - `contract/ready` **必落盘**（§7.2、§7.7 的 100% 指标）；
//   - 降级路径落 `contract/degraded`（§7.7 的"失败到降级可见"要能被审计看到）。
//
// **先落盘再迁状态**是本包唯一不可调换的顺序：`ready` 事件没写下去就不进 `CONTRACT_READY`，
// 于是"处于 READY"与"ready 已落盘"是同一件事，落盘率不可能是 99%。
// 反过来（先迁状态再写审计）在写失败时会留下"能力面已生效但审计缺失"的会话，
// 这正是 I6 禁止的 fail-open。
package contractorch

import (
	"errors"
	"fmt"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/contractexchange"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/contractfsm"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/catalogroot"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// MaxBlobChunk 是 blob 分片上限（§14.2：分片 256KB + 摘要）。
const MaxBlobChunk = 256 * 1024

var (
	// ErrOutOfOrder 表示五步没有按序到达。
	ErrOutOfOrder = errors.New("CONTRACT_OUT_OF_ORDER: 契约消息未按 open→offer→plan→ack→ready 到达")
	// ErrEntryTooLarge 表示单条目录条目本身就超过分片上限（无法分批，只能拒绝）。
	ErrEntryTooLarge = errors.New("SCHEMA_INCOMPATIBLE: 单条目录条目超过 blob 分片上限")
	// ErrChunkBroken 表示分片摘要或序号不符（丢片、错序、被改）。
	ErrChunkBroken = errors.New("SCHEMA_INCOMPATIBLE: blob 分片不完整或摘要不符")
	// ErrRootMismatch 表示重装后的目录根与声明不符。
	ErrRootMismatch = errors.New("SCHEMA_INCOMPATIBLE: 重装目录根与声明不一致")
)

// Options 是编排器的构造参数。
type Options struct {
	Policy   contractexchange.Policy
	Session  string
	SceneRef string
	// Now 返回毫秒时间戳；为 nil 时取 0（审计记录允许 0，便于向量复现）。
	Now func() int64
}

// Orchestrator 是一条会话上的契约编排实例。
type Orchestrator struct {
	fsm     *contractfsm.Machine
	chain   *audit.Chain
	opt     Options
	next    int
	verdict contractexchange.Verdict
}

// New 构造编排器。`chain` 不得为 nil：没有审计端的契约编排会退化成
// "ready 事件可能丢"的实现，与 §7.7 的 100% 落盘指标冲突。
func New(opt Options, chain *audit.Chain) (*Orchestrator, error) {
	if chain == nil {
		return nil, errors.New("contractorch: 审计链不得为空")
	}
	if opt.Policy == "" {
		opt.Policy = contractexchange.PolicyCompat
	}
	if opt.Now == nil {
		opt.Now = func() int64 { return 0 }
	}
	return &Orchestrator{fsm: contractfsm.New(), chain: chain, opt: opt}, nil
}

// State 返回当前契约状态。
func (o *Orchestrator) State() contractfsm.State { return o.fsm.State() }

// Verdict 返回最近一次 `contract/plan` 的兼容裁决。
func (o *Orchestrator) Verdict() contractexchange.Verdict { return o.verdict }

// EffectiveCaps 返回该端实际可用的能力（未回签或非 READY 时为空）。
func (o *Orchestrator) EffectiveCaps(caps []string) []string { return o.fsm.EffectiveCaps(caps) }

// expect 校验"第 n 步必须是 step"。
func (o *Orchestrator) expect(step contractexchange.Step) error {
	if o.next >= len(contractexchange.Order) || contractexchange.Order[o.next] != step {
		want := "（已走完）"
		if o.next < len(contractexchange.Order) {
			want = string(contractexchange.Order[o.next])
		}
		return fmt.Errorf("%w：收到 %s，期望 %s", ErrOutOfOrder, step, want)
	}
	return nil
}

// Open 处理 `contract/open`：校验字段与顺序，迁入 `CONTRACT_PENDING`。
func (o *Orchestrator) Open(msg map[string]any) error {
	if err := o.expect(contractexchange.StepOpen); err != nil {
		return err
	}
	if err := contractexchange.ValidateStep(contractexchange.StepOpen, msg); err != nil {
		return err
	}
	if _, err := o.fsm.Fire(contractfsm.EvOpen); err != nil {
		return err
	}
	o.next++
	return nil
}

// Offer 处理 `contract/offer`。
func (o *Orchestrator) Offer(msg map[string]any) error {
	if err := o.expect(contractexchange.StepOffer); err != nil {
		return err
	}
	if err := contractexchange.ValidateStep(contractexchange.StepOffer, msg); err != nil {
		return err
	}
	o.next++
	return nil
}

// Plan 处理 `contract/plan`：按 §7.4 裁决，破坏性变更进 DEGRADED，需对账进 RECONCILING。
func (o *Orchestrator) Plan(msg map[string]any, push, pull, conflict, unknown []string) (contractexchange.Verdict, error) {
	if err := o.expect(contractexchange.StepPlan); err != nil {
		return "", err
	}
	if err := contractexchange.ValidateStep(contractexchange.StepPlan, msg); err != nil {
		return "", err
	}
	v, degraded, err := contractexchange.Apply(o.opt.Policy, push, pull, conflict, unknown)
	o.verdict = v
	if err != nil {
		// strict 下任何差异都断链（§7.4）：状态机转 DEGRADED，并留审计。
		_, _ = o.fsm.Fire(contractfsm.EvValidationFail)
		o.degradeAudit(v, "strict_fail")
		return v, err
	}
	if degraded {
		_, _ = o.fsm.Fire(contractfsm.EvValidationFail)
		o.degradeAudit(v, "incompatible")
		return v, nil
	}
	if len(push)+len(pull) > 0 {
		if _, err := o.fsm.Fire(contractfsm.EvNeedReconcile); err != nil {
			return v, err
		}
	}
	o.next++
	return v, nil
}

// Ack 处理 `contract/ack`。`accepted=false` 表示 Node 拒绝该 plan：
// 保持 PENDING、不置回签位，由 Hub 重发或降级（§7.7）。
func (o *Orchestrator) Ack(msg map[string]any, accepted bool) error {
	if err := o.expect(contractexchange.StepAck); err != nil {
		return err
	}
	if err := contractexchange.ValidateStep(contractexchange.StepAck, msg); err != nil {
		return err
	}
	if !accepted {
		return fmt.Errorf("%w：Node 未接受 plan", contractfsm.ErrMissingAck)
	}
	if _, err := o.fsm.Fire(contractfsm.EvAck); err != nil {
		return err
	}
	o.next++
	return nil
}

// Ready 处理 `contract/ready`：**先落审计，再迁状态**（见包注释）。
//
// 落盘失败返回错误，状态停在 `CONTRACT_PENDING/RECONCILING`，能力面为空。
// 这样"READY"只可能出现在"ready 已落盘"之后，100% 落盘率由控制流保证，而不是靠统计。
func (o *Orchestrator) Ready(msg map[string]any) error {
	if err := o.expect(contractexchange.StepReady); err != nil {
		return err
	}
	if err := contractexchange.ValidateStep(contractexchange.StepReady, msg); err != nil {
		return err
	}
	if !o.fsm.CanReady() {
		// 预检失败时不写 ready 审计（那条记录会是真的"假话"），直接走降级路径。
		_, _ = o.fsm.Fire(contractfsm.EvReady)
		o.degradeAudit("", "missing_ack")
		return contractfsm.ErrMissingAck
	}

	root, _ := msg["session_contract_root"].(string)
	digest, err := audit.PayloadDigest(map[string]any{
		"session_contract_root": root,
		"verdict":               string(o.verdict),
	})
	if err != nil {
		return err
	}
	if _, err := o.chain.Append(audit.Record{
		Type:          audit.TypeContractReady,
		Actor:         "hub",
		Session:       o.opt.Session,
		Ts:            o.opt.Now(),
		PayloadDigest: digest,
		SceneRef:      o.opt.SceneRef,
	}); err != nil {
		return err
	}
	if _, err := o.fsm.Fire(contractfsm.EvReady); err != nil {
		return err
	}
	o.next++
	return nil
}

// Timeout 记一次契约消息超时：默认 10s、重试 2 次后降级（§7.7）。
//
// 返回是否已进入 `CONTRACT_DEGRADED`。
func (o *Orchestrator) Timeout() (bool, error) {
	_, err := o.fsm.Fire(contractfsm.EvTimeout)
	if err != nil {
		return o.fsm.State() == contractfsm.ContractDegraded, err
	}
	if o.fsm.State() == contractfsm.ContractDegraded {
		o.degradeAudit("", o.fsm.Reason())
		return true, nil
	}
	return false, nil
}

// degradeAudit 落一条 `contract/degraded`。审计失败不掩盖原错误：
// 调用方拿到的是契约结论，审计结论由 chain 自己的 degraded 状态承担。
func (o *Orchestrator) degradeAudit(verdict contractexchange.Verdict, reason string) {
	digest, err := audit.PayloadDigest(map[string]any{
		"reason":  reason,
		"verdict": string(verdict),
		"state":   o.fsm.State().String(),
	})
	if err != nil {
		return
	}
	_, _ = o.chain.Append(audit.Record{
		Type:          audit.TypeContractDegraded,
		Actor:         "hub",
		Session:       o.opt.Session,
		Ts:            o.opt.Now(),
		PayloadDigest: digest,
		SceneRef:      o.opt.SceneRef,
	})
}

// Chunk 是目录条目的一批 blob 分片。
type Chunk struct {
	Index   int              `json:"index"`
	Total   int              `json:"total"`
	Digest  string           `json:"digest"`
	Entries []map[string]any `json:"entries"`
}

// SplitEntries 把目录条目按 JCS 序列化大小切成不超过 `limit` 字节的分片。
//
// 单条条目超过上限时直接拒绝（`ErrEntryTooLarge`）——分片是"多条目装一帧"，
// 不是"把一条拆开"，拆开会让条目的签名失去意义。
func SplitEntries(entries []map[string]any, limit int) ([]Chunk, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("%w：分片上限 %d", ErrEntryTooLarge, limit)
	}
	var groups [][]map[string]any
	cur := []map[string]any{}
	for _, e := range entries {
		one, err := jcs.Canonicalize([]map[string]any{e})
		if err != nil {
			return nil, err
		}
		if len(one) > limit {
			return nil, fmt.Errorf("%w：%d 字节 > %d", ErrEntryTooLarge, len(one), limit)
		}
		withCur := append(append([]map[string]any{}, cur...), e)
		blob, err := jcs.Canonicalize(withCur)
		if err != nil {
			return nil, err
		}
		if len(blob) > limit {
			groups = append(groups, cur)
			cur = []map[string]any{e}
			continue
		}
		cur = withCur
	}
	groups = append(groups, cur)

	out := make([]Chunk, len(groups))
	for i, g := range groups {
		sum, err := jcs.Hash(g)
		if err != nil {
			return nil, err
		}
		out[i] = Chunk{Index: i, Total: len(groups), Digest: catalogroot.Format(sum), Entries: g}
	}
	return out, nil
}

// Reassemble 校验并重装分片：序号连续、片摘要逐片重算、重装目录根与声明一致。
//
// 三件事缺一不可：只校验序号挡不住篡改，只校验摘要挡不住丢片，
// 不比对根则"每片都对但合起来不是那个目录"仍然能过。
func Reassemble(chunks []Chunk, wantRoot string) ([]map[string]any, error) {
	if len(chunks) == 0 {
		return nil, fmt.Errorf("%w：分片为空", ErrChunkBroken)
	}
	total := chunks[0].Total
	if len(chunks) != total {
		return nil, fmt.Errorf("%w：分片数 %d ≠ total %d", ErrChunkBroken, len(chunks), total)
	}
	var out []map[string]any
	for i, c := range chunks {
		if c.Index != i || c.Total != total {
			return nil, fmt.Errorf("%w：第 %d 片序号/总数不符", ErrChunkBroken, i)
		}
		sum, err := jcs.Hash(c.Entries)
		if err != nil {
			return nil, err
		}
		if c.Digest != catalogroot.Format(sum) {
			return nil, fmt.Errorf("%w：第 %d 片摘要不符", ErrChunkBroken, i)
		}
		out = append(out, c.Entries...)
	}
	root, err := catalogroot.Root(out)
	if err != nil {
		return nil, err
	}
	if wantRoot != "" && catalogroot.Format(root) != wantRoot {
		return nil, fmt.Errorf("%w：重装根 %s ≠ 声明 %s", ErrRootMismatch, catalogroot.Format(root), wantRoot)
	}
	return out, nil
}
