package f02test

// F-02 的回归判据：**唯一准入点可被装配、拒绝可被判读、租约可被带进 ctx**。
//
// 三条都能在无网络、无模型的情况下断言：
//  1. 装配开关存在且类型固定（缺一个即编译失败，装配层就接不上）；
//  2. 拒绝的外发码与 `reason` 取值落在 `hbs/9` 的闭集里（准入带 admission，预算硬限不带）；
//  3. 租约在 ctx 上的读写口径一致——治理层核验的就是准入点签发的同一份。

import (
	"context"
	"testing"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/hubsvc"
)

func TestF02_RejectCodeAndReasonClosedSet(t *testing.T) {
	if hubsvc.CodeCapabilityUnavailable != "CAPABILITY_UNAVAILABLE" {
		t.Fatalf("准入拒绝外发码 = %q，闭集值是 CAPABILITY_UNAVAILABLE", hubsvc.CodeCapabilityUnavailable)
	}
	if hubsvc.CodeBudgetHardStop != "BUDGET_HARD_STOP" {
		t.Fatalf("预算硬限外发码 = %q，闭集值是 BUDGET_HARD_STOP", hubsvc.CodeBudgetHardStop)
	}
	if hubsvc.ReasonAdmission != "admission" {
		t.Fatalf("reason = %q，闭集值是 admission", hubsvc.ReasonAdmission)
	}
	admission := &hubsvc.AdmitReject{Code: hubsvc.CodeCapabilityUnavailable, Reason: "no_slot"}
	if got := admission.WireReason(); got != hubsvc.ReasonAdmission {
		t.Fatalf("准入拒绝的 reason = %q，期望 admission", got)
	}
	budget := &hubsvc.AdmitReject{Code: hubsvc.CodeBudgetHardStop, Reason: "budget_hard_stop"}
	if got := budget.WireReason(); got != "" {
		t.Fatalf("预算硬限不应带 reason（闭集里没有它的取值），实得 %q", got)
	}
	if err := admission.Error(); err == "" {
		t.Fatal("拒绝应带可读的错误串")
	}
}

func TestF02_LeaseContextRoundTrip(t *testing.T) {
	lease := &hubsvc.TurnLease{
		ID: "lease-1", TurnID: "t-i-1", IntentID: "i-1",
		SessionID: "s-1", UserID: "u-1", SlotID: "slot-1",
		SceneRef: "scene", Expires: time.Unix(1700000000, 0),
	}
	ctx := hubsvc.ContextWithTurnLease(context.Background(), lease)
	got, ok := hubsvc.TurnLeaseFrom(ctx)
	if !ok || got != lease {
		t.Fatalf("租约往返不一致: %+v %v", got, ok)
	}
	// 没挂租约的 ctx 必须判不存在：治理层据此 fail closed，而不是拿到零值放行。
	if _, ok := hubsvc.TurnLeaseFrom(context.Background()); ok {
		t.Fatal("空 ctx 不应取到租约")
	}
	if ctx2 := hubsvc.ContextWithTurnLease(context.Background(), nil); ctx2 == nil {
		t.Fatal("nil 租约不应返回 nil ctx")
	}
}

func TestF02_AssemblyHooksAcceptable(t *testing.T) {
	var admit hubsvc.AdmitFunc = func(req hubsvc.AdmitRequest) (*hubsvc.TurnLease, error) {
		// 字段必须齐：少一个装配层就传不进来（编译期即判）。
		if req.TurnID == "" || req.IntentID == "" || req.SessionID == "" || req.UserID == "" {
			return nil, &hubsvc.AdmitReject{Code: hubsvc.CodeCapabilityUnavailable, Reason: "admission", Detail: "缺字段"}
		}
		return &hubsvc.TurnLease{TurnID: req.TurnID, IntentID: req.IntentID, SessionID: req.SessionID, UserID: req.UserID, SceneRef: req.SceneRef}, nil
	}
	hubsvc.SetAdmission(admit)
	hubsvc.SetLeaseRelease(func(*hubsvc.TurnLease) {})
	hubsvc.SetProviderMetered(func(string) bool { return false })
	// 收尾置空：回归测试之间不共享装配状态（单个进程只应有一个 Server，规划 §9）。
	hubsvc.SetAdmission(nil)
	hubsvc.SetLeaseRelease(nil)
	hubsvc.SetProviderMetered(nil)
}
