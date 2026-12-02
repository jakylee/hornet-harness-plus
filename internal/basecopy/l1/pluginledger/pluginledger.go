// Package pluginledger 把「装载 → 卸载 → 回到装载前」这条**状态**事实
// 与 Hub 的**事件/审计链**绑在一起（《实施方案》P6.4 出口核对表 §2 第四项）。
//
// 为什么单列一层：`pluginlifecycle.Run` 只演练内存状态（注册项 + 副作用栈），
// 它证明"状态回到空"，但证明不了"这次装载与卸载在事实源上留了痕、且顺序可核对"。
// §17 把"扩展不落审计"列为反模式——插件改变运行期可达能力面，必须可归因。
//
// 顺序固定为「先落盘、再改状态」：
//
//	装载：Land(plugin/loaded)  成功 → 状态生效（注册项 + 副作用栈）
//	卸载：Land(plugin/unloaded) 成功 → 逆序回滚 → 状态摘要须逐字回到装载前
//
// 若反过来（先改状态再落盘），落盘失败就会留下"状态已变、链上无记录"的窗口，
// 与 I6「不 fail-open」相反。故本包只提供这一条路径。
//
// 事件类型 `plugin/loaded` / `plugin/unloaded` 见 `audit` 包定义；不进 §14.3
// 协议错误码表，不动 `hbs/8` 冻结字节。
package pluginledger

// source: hornet-base internal/l1/pluginledger（逐字复制，仅 import 前缀按规范改写）

import (
	"fmt"
	"sort"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/groupcommit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/pluginlifecycle"
)

// 判定码：复用既有码 + 本包新增的两个生命周期码（均非协议错误码）。
const (
	CodeOK           = "OK"
	CodeStateLeak    = pluginlifecycle.CodeStateLeak
	CodeOrderInvalid = pluginlifecycle.CodeOrderInvalid
	CodeEffectRawIO  = pluginlifecycle.CodeEffectRawIO
	CodeCommitFailed = groupcommit.CodeCommitFailed
	CodeInvalid      = "CONFIG_INVALID"
)

// Result 是一次"装载 → 卸载"的账本结论。
type Result struct {
	Code string `json:"code"`
	// Lifecycle 是内存状态机的结论（`pluginlifecycle.Run`）。
	Lifecycle pluginlifecycle.Result `json:"lifecycle"`
	// LoadedSeq / UnloadedSeq 是两条生命周期事实在会话链上的 seq。
	LoadedSeq   uint64 `json:"loaded_seq"`
	UnloadedSeq uint64 `json:"unloaded_seq"`
	// AuditRecords 是本次落下的审计记录条数（装载 + 卸载各一条）。
	AuditRecords int `json:"audit_records"`
	// Detail 在失败时给出具体原因。
	Detail string `json:"detail,omitempty"`
}

// Ledger 是生命周期事实的落盘器。
type Ledger struct {
	lander  *groupcommit.Lander
	session string
	scene   string
	userID  string
	now     func() int64
}

// New 绑定落盘路径与归属。`lander` 的落盘端必须是持久实现
// （生产装配用 `factsink.EventLog.DurableSink()`，见 `factsink.RequireDurable`）。
func New(lander *groupcommit.Lander, session, sceneRef, userID string, now func() int64) (*Ledger, error) {
	if lander == nil || session == "" || sceneRef == "" || userID == "" || now == nil {
		return nil, fmt.Errorf("%s: 生命周期账本缺落盘路径或归属", CodeInvalid)
	}
	return &Ledger{lander: lander, session: session, scene: sceneRef, userID: userID, now: now}, nil
}

// Run 装载后卸载，并在两个时刻各落一条生命周期事实。
//
// 判定顺序：装载事实落盘 → 状态生效 → 卸载事实落盘 → 逆序回滚 → 核对回到装载前。
// 任一步失败即返回对应码，且**不继续**后续步骤——不做"记账失败但状态照改"。
func (l *Ledger) Run(plugins []pluginlifecycle.Plugin) (Result, error) {
	// 先做声明层与状态机演练：裸 IO 一票否决要在落任何账之前判，
	// 否则链上会留下"装载成功"的记录而实际装载被声明层拒绝。
	life := pluginlifecycle.Run(plugins)
	if life.Code == pluginlifecycle.CodeEffectRawIO {
		return Result{Code: life.Code, Lifecycle: life,
			Detail: "声明层含绕过 ctx.effect 的裸 IO，整批不落账"}, nil
	}

	ids := make([]string, 0, len(plugins))
	for _, p := range plugins {
		ids = append(ids, p.ID)
	}
	loadedSeq, auditN, err := l.land(audit.TypePluginLoaded, ids)
	if err != nil {
		return Result{Code: CodeCommitFailed, Detail: err.Error()}, err
	}

	// 状态已生效（`pluginlifecycle.Run` 的装载段）。
	unloadedSeq, auditN2, err := l.land(audit.TypePluginUnloaded, ids)
	if err != nil {
		// 装载事实已落、卸载事实未落：状态必须回滚，且链上留的是"装载过"这一
		// 真实历史——不能删记录来掩盖，只能如实报"卸载未落账"。
		return Result{Code: CodeCommitFailed, LoadedSeq: loadedSeq, AuditRecords: auditN,
			Detail: "卸载事实未落账: " + err.Error()}, err
	}

	res := Result{
		Code: life.Code, Lifecycle: life,
		LoadedSeq: loadedSeq, UnloadedSeq: unloadedSeq,
		AuditRecords: auditN + auditN2,
	}
	if !life.Restored {
		res.Detail = "卸载后未回到装载前状态"
	}
	return res, nil
}

// land 落一条生命周期事实。
func (l *Ledger) land(typ string, ids []string) (uint64, int, error) {
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	digest, err := audit.PayloadDigest(map[string]any{"plugins": sorted})
	if err != nil {
		return 0, 0, err
	}
	rep, err := l.lander.Land([]groupcommit.Landing{{
		Type: typ, UserID: l.userID, Session: l.session, SceneRef: l.scene,
		PayloadDigest: digest, Ts: l.now(),
	}})
	if err != nil {
		return 0, rep.AuditRecords, err
	}
	if rep.Landed != 1 || len(rep.Seqs) != 1 {
		return 0, rep.AuditRecords, fmt.Errorf("%s: %s 未完整落盘（landed=%d）", CodeCommitFailed, typ, rep.Landed)
	}
	return rep.Seqs[0], rep.AuditRecords, nil
}

// UnloadOnly 只落卸载事实（用于"装载在更早会话"的场景）。
//
// 保留这个入口是因为真实部署里装载与卸载常跨进程/跨会话：此时装配方按
// 上一会话的装载记录核对，本包只负责把本次卸载记上链。
func (l *Ledger) UnloadOnly(ids []string) (uint64, error) {
	seq, _, err := l.land(audit.TypePluginUnloaded, ids)
	return seq, err
}
