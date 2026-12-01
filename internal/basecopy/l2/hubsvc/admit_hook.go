package hubsvc

// admit_hook.go 是 F-02 的装配面：把「唯一准入检查点」从 Hub 回合循环接到产品层。
//
// 为什么用钩子而不是在 `AuthOptions` 里加字段：`auth.go` 已由 F-10 持有补丁，同一文件
// 再挂第二个 F 会让「上游源 + 单个 patch 前向重放」的判据失效（G-01 逐文件重放）。
// 因此准入接口落在本文件（F-02 新增文件）、回合循环里只插一次调用。
//
// 边界：本文件只有接口、租约的 ctx 载体与两个装配开关，不含任何准入策略；
// 策略在 `internal/harness/admission`，拒绝码与终态口径在 A-01 §2.3–§2.4。

import (
	"context"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/turn"
)

// 外发码：沿用 §14.3 既有协议码，不新增（A-01 §2.5）。
const (
	CodeCapabilityUnavailable = "CAPABILITY_UNAVAILABLE"
	CodeBudgetHardStop        = "BUDGET_HARD_STOP"
)

// ReasonAdmission 是 `CAPABILITY_UNAVAILABLE` 在准入拒绝上的 `reason` 取值（`hbs/9` 闭集）。
const ReasonAdmission = "admission"

// AdmitRequest 是一次回合准入请求。
type AdmitRequest struct {
	SessionID string
	UserID    string
	DeviceID  string
	IntentID  string
	TurnID    string
	SceneRef  string
}

// TurnLease 是准入点签发、随 ctx 传给模型治理层的回合级租约。
type TurnLease struct {
	ID        string
	TurnID    string
	IntentID  string
	SessionID string
	UserID    string
	SlotID    string
	SceneRef  string
	Expires   time.Time
}

// AdmitReject 是一次准入拒绝；`Reason` 只进审计，`Code` 可外发。
type AdmitReject struct {
	Code   string
	Reason string
	Detail string
}

func (r *AdmitReject) Error() string { return r.Code + "/" + r.Reason + ": " + r.Detail }

// WireReason 返回 `hbs/9` 错误帧里的 `reason`：只有准入类拒绝带 `admission`，
// 预算硬限不带（闭集里没有它的取值，A-01 §2.5）。
func (r *AdmitReject) WireReason() string {
	if r.Code == CodeCapabilityUnavailable {
		return ReasonAdmission
	}
	return ""
}

// AdmitFunc 是准入钩子：返回 (nil, nil) 表示放行。
type AdmitFunc func(req AdmitRequest) (*TurnLease, error)

var (
	admissionHook AdmitFunc
	leaseRelease  func(*TurnLease)
	providerMeter func(string) bool
)

// SetAdmission 装配准入钩子（进程内单 Server，规划 §9）。
func SetAdmission(fn AdmitFunc) { admissionHook = fn }

// SetLeaseRelease 装配租约释放钩子：回合结束后由准入层回收槽位。
func SetLeaseRelease(fn func(*TurnLease)) { leaseRelease = fn }

// SetProviderMetered 装配「该提供方的计量已由治理层写过」的判定。
//
// 为什么要这个判定：治理层在自己的结算点写 `cost/meter`（A-02 §2.5 要求计量先于
// settled），Hub 若在回合末再写一次，同一回合会出现两条计量——同一个金额真值被记两遍。
func SetProviderMetered(fn func(string) bool) { providerMeter = fn }

// admitTurn 在回合循环里调用一次；返回租约即放行。
func (a *Authenticator) admitTurn(sess *Session, owner, intentID, turnID string) (*TurnLease, *AdmitReject) {
	if admissionHook == nil {
		return nil, nil
	}
	req := AdmitRequest{
		SessionID: sess.ID(), UserID: owner, DeviceID: sess.DeviceID(),
		IntentID: intentID, TurnID: turnID, SceneRef: a.sceneRef,
	}
	lease, err := admissionHook(req)
	if err != nil {
		if rej, ok := err.(*AdmitReject); ok {
			return nil, rej
		}
		return nil, &AdmitReject{Code: CodeCapabilityUnavailable, Reason: "admission", Detail: err.Error()}
	}
	return lease, nil
}

// releaseTurn 归还租约（回合结束或出错都必须调用，否则槽位要等 TTL 回收）。
func (a *Authenticator) releaseTurn(lease *TurnLease) {
	if lease == nil || leaseRelease == nil {
		return
	}
	leaseRelease(lease)
}

// recordTurnMeter 是回合末计量：治理提供方的账已在结算点写过，这里跳过；
// 其余提供方（如 echo，本来就不写）按原路走。
func (a *Authenticator) recordTurnMeter(rec turn.Record, userID, sessionID string) error {
	if providerMeter != nil && providerMeter(rec.Provider) {
		return nil
	}
	return a.recordMeter(rec, userID, sessionID)
}

// leaseKey 是租约在 ctx 里的键类型（不导出，避免别的包伪造一个同名字段）。
type leaseKey struct{}

// ContextWithTurnLease 把租约挂到 ctx 上。
func ContextWithTurnLease(ctx context.Context, lease *TurnLease) context.Context {
	if lease == nil {
		return ctx
	}
	return context.WithValue(ctx, leaseKey{}, lease)
}

// TurnLeaseFrom 从 ctx 取租约；模型治理层用它核验「本回合确实过了准入」。
func TurnLeaseFrom(ctx context.Context) (*TurnLease, bool) {
	if ctx == nil {
		return nil, false
	}
	l, ok := ctx.Value(leaseKey{}).(*TurnLease)
	return l, ok
}
