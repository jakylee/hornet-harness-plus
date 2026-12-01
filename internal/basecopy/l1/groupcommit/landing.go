package groupcommit

// 落盘完整性（《权威方案》§10.5 审计事件表、§12.4 计量、§13.1 会话事实、I6）。
//
// 三条规则：
//  1. **必落事件落不下去，动作就不能算成功**：`contract/ready`、计量、审批、审计、
//     安全类事件标 `Required`；落盘失败时返回错误并计入 `RequiredLost`，调用方据此
//     拒绝对应动作（`AUDIT_DEGRADED` / `FACT_COMMIT_FAILED`）。
//  2. **不 fail-open**：任何落盘失败都必须以错误码回到调用方，不存在"记不上就算了"
//     的分支；审计链进 degraded 后，高风险（`state_change`）动作一律拒。
//  3. **降级不等于全停**：只读动作在 degraded 下仍放行，但审计记录确实没落，
//     因此逐条计入 `AuditSkipped` 显式报出，不静默。
//
// 顺序是"审计先行、事件后落"：审计写失败 → 动作不发生（事件不入链）；
// 事件批落盘失败 → 审计已多一条、动作未发生，报 `AuditOnly`。
// 后者是刻意选择的偏向：审计宁可多记一次未完成的动作，也不能少记。

import (
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/factlayers"
)

// side_effect 两档，与 `internal/l1/audit` 同口径（只读 / 改变状态）。
const (
	SideEffectReadOnly    = audit.SideEffectReadOnly
	SideEffectStateChange = audit.SideEffectStateChange
)

// 审计表里已点名、但 `audit` 包未导出常量的三类事件（§12.4 计量、§13.1 审批）。
const (
	TypeApprovalRequest  = "approval/request"
	TypeApprovalDecision = "approval/decision"
	TypeCostMeter        = "cost/meter"
)

// Class 是一个事件类型的落盘等级。
type Class struct {
	Type       string `json:"type"`
	SideEffect string `json:"side_effect"`
	// Required 为真表示"必落"：落不下去时动作必须失败。
	Required bool `json:"required"`
	// Known 为假表示该类型未登记，按**最严**处理（必落 + state_change）。
	Known bool `json:"known"`
}

var classTable = map[string]Class{
	// 契约（§7.2/§7.6）：就绪、变更、冻结、降级、漂移都必须留下痕迹。
	audit.TypeContractReady:         {SideEffect: SideEffectStateChange, Required: true},
	audit.TypeContractChange:        {SideEffect: SideEffectStateChange, Required: true},
	audit.TypeContractFreeze:        {SideEffect: SideEffectStateChange, Required: true},
	audit.TypeContractDegraded:      {SideEffect: SideEffectStateChange, Required: true},
	audit.TypeContractDriftDetected: {SideEffect: SideEffectStateChange, Required: true},

	// 配置、握手与鉴权拒绝（§7.6/§9）：拒绝本身就是安全事实。
	audit.TypeConfigForbidden:     {SideEffect: SideEffectStateChange, Required: true},
	audit.TypeConfigInvalid:       {SideEffect: SideEffectStateChange, Required: true},
	audit.TypeHandshakeRefused:    {SideEffect: SideEffectStateChange, Required: true},
	audit.TypeAuthzCrossUser:      {SideEffect: SideEffectStateChange, Required: true},
	audit.TypeAuthNotSelfAsserted: {SideEffect: SideEffectStateChange, Required: true},
	audit.TypeAuthFailed:          {SideEffect: SideEffectStateChange, Required: true},

	// 会话（§8.4/§13.1）：代际切换、降级、断连、时钟漂移、重连。
	audit.TypeSessionEpochChanged: {SideEffect: SideEffectStateChange, Required: true},
	audit.TypeSessionDegraded:     {SideEffect: SideEffectStateChange, Required: true},
	audit.TypeSessionDisconnected: {SideEffect: SideEffectStateChange, Required: true},
	audit.TypeSessionClockSkew:    {SideEffect: SideEffectReadOnly, Required: true},
	// 重连是会话安全事实（P5.3）：落不下去时"重连成功"不能成立。
	audit.TypeSessionResumed: {SideEffect: SideEffectStateChange, Required: true},

	// 审计自身的锚点与降级（§9.2）。
	audit.TypeAuditCheckpoint: {SideEffect: SideEffectStateChange, Required: true},
	audit.TypeAuditDegraded:   {SideEffect: SideEffectStateChange, Required: true},

	// 审批（§13.1）：请求与决定都改状态。
	TypeApprovalRequest:  {SideEffect: SideEffectStateChange, Required: true},
	TypeApprovalDecision: {SideEffect: SideEffectStateChange, Required: true},

	// 计量（§12.4）：不改场景状态，但必须落——计量缺口直接等于账目缺口。
	TypeCostMeter: {SideEffect: SideEffectReadOnly, Required: true},

	// 插件生命周期（P6.4）：装载/卸载改变运行期可达能力面，属 state_change 且必落。
	// 未登记的类型本来就按"最严"处理；显式登记是为了让 `Classify` 的 Known=true
	// 与 side_effect 判定有据可查，不依赖"忘记登记也安全"这条兜底。
	audit.TypePluginLoaded:   {SideEffect: SideEffectStateChange, Required: true},
	audit.TypePluginUnloaded: {SideEffect: SideEffectStateChange, Required: true},

	// 低风险观测：进审计链，但不阻断动作。
	"intent/echo":            {SideEffect: SideEffectReadOnly, Required: false},
	"tool/result":            {SideEffect: SideEffectReadOnly, Required: false},
	audit.TypeRenderFallback: {SideEffect: SideEffectReadOnly, Required: false},
}

// Classify 返回事件类型的落盘等级。未登记的类型按最严处理：
// `Required=true` + `state_change`——新增事件类型不会因为"忘了登记"而静默降级，
// 只会因为"没登记"而被当成高风险（保守默认，不需要新错误码）。
func Classify(t string) Class {
	if c, ok := classTable[t]; ok {
		c.Type = t
		c.Known = true
		return c
	}
	return Class{Type: t, SideEffect: SideEffectStateChange, Required: true}
}

// Landing 是一次待落的事实。
type Landing struct {
	Type          string
	UserID        string
	Session       string
	SceneRef      string
	PayloadDigest string
	Ts            int64
	// Epoch 为 0 时取 1（会话首代）；代际切换由 `Hub.SetEpoch` 负责，不由本包改。
	Epoch uint64
}

// BatchReport 是一次批量落盘的判定结果。
//
// `AuditOnly` 是"审计记了、动作没落"的条数：它不为零时动作必须被当成未发生，
// 但审计链上留下了一条未完成动作——这是有意的偏向（高估而非低估动作）。
type BatchReport struct {
	Code         string       `json:"code"`
	Classes      []Class      `json:"classes"`
	AuditRecords int          `json:"audit_records"`
	AuditSkipped int          `json:"audit_skipped,omitempty"`
	AuditOnly    int          `json:"audit_only,omitempty"`
	Landed       int          `json:"landed"`
	Rejected     int          `json:"rejected,omitempty"`
	RequiredLost int          `json:"required_lost,omitempty"`
	Checkpoints  []Checkpoint `json:"checkpoints,omitempty"`
	Writes       uint64       `json:"writes"`
	Seqs         []uint64     `json:"seqs,omitempty"`
}

// Lander 把"审计链 + 事件批"串成唯一落盘路径。
type Lander struct {
	chain   *audit.Chain
	cm      *Committer
	density uint64
}

// NewLander 绑定审计链与批提交器。`density` 必须与批提交器一致：
// 两处密度不同时"checkpoint 位置"没有唯一答案，判定也就无从谈起。
func NewLander(chain *audit.Chain, cm *Committer, density uint64) (*Lander, error) {
	if chain == nil {
		// 没有审计链的落盘路径必然 fail-open：写失败无处可报。
		return nil, errf(CodeConfigInvalid, "落盘完整性必须有审计链（无审计链即 fail-open）")
	}
	if cm == nil {
		return nil, errf(CodeConfigInvalid, "落盘完整性必须绑定批提交器")
	}
	if density != cm.Density() {
		return nil, errf(CodeConfigInvalid, "审计 checkpoint 密度 %d 与批提交口径 %d 不一致", density, cm.Density())
	}
	return &Lander{chain: chain, cm: cm, density: density}, nil
}

// Land 把一批事实按"分类 → 审计 → 事件一次落盘"的顺序落下。
//
// 逐条判定：
//  1. 分类；
//  2. 审计链 degraded 时 `state_change` 一律拒（`AUDIT_DEGRADED`），事件不入批；
//  3. 审计链 degraded 时只读动作跳过审计（`AuditSkipped++`）并放行；
//  4. 否则先写审计记录，写失败即该条被拒（`AUDIT_DEGRADED`，此后链已 degraded）；
//  5. 通过者进批，最后**一次**落盘。
func (l *Lander) Land(batch []Landing) (BatchReport, error) {
	rep := BatchReport{Code: CodeOK}
	accepted := make([]factlayers.Event, 0, len(batch))
	firstFail := ""

	reject := func(cls Class) {
		rep.Rejected++
		if cls.Required {
			rep.RequiredLost++
		}
		if firstFail == "" {
			firstFail = CodeAuditDegraded
		}
	}

	for _, in := range batch {
		cls := Classify(in.Type)
		rep.Classes = append(rep.Classes, cls)

		if err := l.chain.AllowSideEffect(cls.SideEffect); err != nil {
			reject(cls)
			continue
		}
		wasAudited := true
		if l.chain.Degraded() {
			// 只读动作放行；审计记录确实没落，显式记账，不静默。
			rep.AuditSkipped++
			wasAudited = false
		} else if _, err := l.chain.Append(audit.Record{
			Type:          in.Type,
			Actor:         in.UserID,
			Session:       in.Session,
			Ts:            in.Ts,
			PayloadDigest: in.PayloadDigest,
			SceneRef:      in.SceneRef,
			UserID:        in.UserID,
		}); err != nil {
			reject(cls)
			continue
		} else {
			rep.AuditRecords++
		}

		head := l.cm.Head()
		epoch := in.Epoch
		if epoch == 0 {
			epoch = 1
		}
		ev := factlayers.Event{
			Seq:           head.Next(),
			Epoch:         epoch,
			Type:          in.Type,
			SceneRef:      in.SceneRef,
			UserID:        in.UserID,
			PayloadDigest: in.PayloadDigest,
			PrevHash:      head.Hash,
		}
		// 立即入批：下一条的 `Head()` 才看得到它，否则整批会共用同一个 seq。
		if err := l.cm.Enqueue(ev, wasAudited); err != nil {
			return rep, err
		}
		accepted = append(accepted, ev)
	}

	r, err := l.cm.Commit()
	rep.Writes = r.Writes
	rep.Checkpoints = r.Checkpoints
	if err != nil {
		// 审计已写、事件未落：动作按未发生处理，但审计链上多了一条记录。
		rep.Code = CodeOf(err)
		rep.AuditOnly = len(accepted)
		rep.RequiredLost += requiredCount(accepted)
		rep.Rejected += len(accepted)
		return rep, err
	}
	rep.Landed = r.Committed
	for _, ev := range accepted {
		rep.Seqs = append(rep.Seqs, ev.Seq)
	}
	if firstFail != "" {
		rep.Code = firstFail
		return rep, errf(firstFail, "%d 条被拒（必落未落 %d 条），已落 %d 条",
			rep.Rejected, rep.RequiredLost, rep.Landed)
	}
	return rep, nil
}

func requiredCount(evs []factlayers.Event) int {
	n := 0
	for _, ev := range evs {
		if Classify(ev.Type).Required {
			n++
		}
	}
	return n
}

// Committer 暴露批提交器（门禁核对落盘次数与 checkpoint 位置用）。
func (l *Lander) Committer() *Committer { return l.cm }

// Density 返回 checkpoint 密度。
func (l *Lander) Density() uint64 { return l.density }

// Digest 返回运行事实摘要。
func (l *Lander) Digest() string { return l.cm.Digest() }

// AuditHead 返回审计链头摘要（供《落盘完整性记录》引用）。
func (l *Lander) AuditHead() string { return l.chain.Head() }
