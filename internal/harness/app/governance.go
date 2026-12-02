package app

// governance.go 装配阶段 3 的治理链：准入检查点、审批端口、预占账本、模型提供方与计量。
//
// 装配原则（规划 §6.1）：写链先于监听。本文件里任何一步失败都必须在 `hubsvc.Start` 之前
// 返回错误——否则会出现「端口已开、记账没开」的窗口，那正是最容易产生无账单调用的时刻。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/budgetpre"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/meterwriter"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/turn"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/admin"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/hubsvc"
	"github.com/jakylee/hornet-harness-plus/internal/harness/admission"
	"github.com/jakylee/hornet-harness-plus/internal/harness/approvalref"
	"github.com/jakylee/hornet-harness-plus/internal/harness/config"
	"github.com/jakylee/hornet-harness-plus/internal/harness/modelgw"
	"github.com/jakylee/hornet-harness-plus/internal/harness/reservation"
)

// Governance 是装配好的治理链。关停顺序与装配相反。
type Governance struct {
	Gate     *admission.Gate
	Ledger   *reservation.Ledger
	Port     *approvalref.Port
	Sink     *modelgw.MeterSink
	Provider *modelgw.Governed
}

// Close 关掉落盘句柄（先账本后计量：账本里的 settled 必须已经指向写下的计量行）。
func (g *Governance) Close() {
	if g == nil {
		return
	}
	hubsvc.SetAdmission(nil)
	hubsvc.SetLeaseRelease(nil)
	hubsvc.SetProviderMetered(nil)
	if g.Ledger != nil {
		_ = g.Ledger.Close()
	}
	if g.Sink != nil {
		_ = g.Sink.Close()
	}
}

// TurnProvider 返回回合执行用的提供方；nil 表示不覆盖（回合走 echo）。
//
// 注意不能直接把 `g.Provider` 当接口返回：nil 指针装进接口是非 nil 接口，
// 回合循环会拿到一个「非空但不可用」的提供方，症状是运行时 panic 而不是回退 echo。
func (g *Governance) TurnProvider() turn.Provider {
	if g == nil || g.Provider == nil {
		return nil
	}
	return g.Provider
}

// buildProviders 由配置或注入链得到提供方列表。
func buildProviders(m *config.Model, injected []modelgw.Provider) ([]modelgw.Provider, error) {
	if len(injected) > 0 {
		return injected, nil
	}
	if m == nil {
		return nil, nil
	}
	switch m.Provider {
	case config.ProviderHTTP:
		apiKey := ""
		if m.APIKeyEnv != "" {
			apiKey = os.Getenv(m.APIKeyEnv)
			if apiKey == "" {
				return nil, fmt.Errorf("模型密钥环境变量 %s 未设置", m.APIKeyEnv)
			}
		}
		p, err := modelgw.NewHTTP(modelgw.HTTPConfig{
			BaseURL: m.BaseURL, Model: m.Model, APIKey: apiKey,
			Timeout: time.Duration(m.TimeoutMS) * time.Millisecond,
		})
		if err != nil {
			return nil, err
		}
		return []modelgw.Provider{p}, nil
	case config.ProviderFake:
		// 假提供方的要点是「调用会被数到」，脚本为空即永远成功。
		return []modelgw.Provider{modelgw.NewFake("llm.fake", "fake-1")}, nil
	default:
		return nil, fmt.Errorf("未知 model.provider: %q", m.Provider)
	}
}

// openGovernance 装配治理链；`chain` 非空时覆盖配置推出的提供方（门禁用）。
func openGovernance(cfg *config.Server, identity *admin.Identity, auditLog *hubsvc.AuditLog, chain []modelgw.Provider) (*Governance, error) {
	providers, err := buildProviders(cfg.Model, chain)
	if err != nil {
		return nil, err
	}

	ac := cfg.Admission
	var limits budgetpre.Limits
	var quotaPerCall float64
	if cfg.Model != nil {
		quotaPerCall = cfg.Model.QuotaPerCall
	}
	if ac != nil && ac.BudgetHardTokens != nil {
		limits.Hard = ac.BudgetHardTokens
	}

	port, err := approvalref.New(identity.Priv, 0, limits, nil)
	if err != nil {
		return nil, fmt.Errorf("审批端口装配失败: %w", err)
	}

	ledger, err := reservation.Open(reservation.PathIn(cfg.Admin.Data))
	if err != nil {
		return nil, fmt.Errorf("预占账本不可用: %w", err)
	}

	sink, err := modelgw.OpenMeterSink(filepath.Join(cfg.Admin.Data, "meters.ndjson"))
	if err != nil {
		_ = ledger.Close()
		return nil, fmt.Errorf("计量落盘不可用: %w", err)
	}
	writer, err := meterwriter.New(meterwriter.Config{Role: meterwriter.RoleHub, Sink: sink})
	if err != nil {
		_ = sink.Close()
		_ = ledger.Close()
		return nil, fmt.Errorf("计量写者装配失败: %w", err)
	}

	// 崩溃恢复：上一进程停在「已预占、未结算」时，绝不重发那次调用。
	// 有同摘要的计量行 → 按证据结算；没有 → 转 unknown 等对账。
	settled, unknown, rerr := ledger.Reconcile(meterEvidence(cfg.Admin.Data))
	if rerr != nil {
		_ = ledger.Close()
		return nil, fmt.Errorf("预占账本对账失败: %w", rerr)
	}
	if settled+unknown > 0 {
		// 计数不打印：装配处没有可信的输出流，回填到 stdout 会和 `listening` 挤在一起；
		// 这两个数在账本里按状态可复算（Reserved 归零即对账完成）。
		_ = settled
		_ = unknown
	}

	gateCfg := admission.Config{
		Budget: port.PreTurn,
		OnExpire: func(l admission.Lease) {
			// 过期回收必须留痕：不然「槽位被谁占了一整个 TTL」只能靠猜。
			if auditLog == nil {
				return
			}
			_, _ = auditLog.Append(audit.Record{Type: audit.TypeSessionDegraded}, map[string]any{
				"reason": "lease_expired", "turn_id": l.TurnID, "slot_id": l.SlotID,
			})
		},
	}
	if ac != nil {
		gateCfg.RatePerSecond = ac.RatePerSecond
		gateCfg.Burst = ac.Burst
		gateCfg.TenantQuota = ac.TenantQuota
		gateCfg.QuotaWindow = time.Duration(ac.QuotaWindowSec) * time.Second
		gateCfg.MaxSessions = ac.MaxSessions
		gateCfg.MaxSlots = ac.MaxSlots
		gateCfg.LeaseTTL = time.Duration(ac.LeaseTTLSec) * time.Second
	}
	gate := admission.New(gateCfg)

	g := &Governance{Gate: gate, Ledger: ledger, Port: port, Sink: sink}

	if len(providers) == 0 {
		// 没有模型时不装配治理提供方：回合仍走 echo（阶段 1/2 形态）。
		// 准入仍是唯一检查点，只是从来不会拒绝。
		wireAdmission(g)
		return g, nil
	}

	gov, err := modelgw.New(modelgw.Config{
		Chain: providers, Approvals: port, Ledger: ledger, Meter: writer,
		Quota: quotaPerCall,
		Leases: func(ctx context.Context) (modelgw.Lease, bool) {
			l, ok := hubsvc.TurnLeaseFrom(ctx)
			if !ok {
				return modelgw.Lease{}, false
			}
			return modelgw.Lease{
				ID: l.ID, TurnID: l.TurnID, IntentID: l.IntentID, SessionID: l.SessionID,
				UserID: l.UserID, SlotID: l.SlotID, SceneRef: l.SceneRef, Expires: l.Expires,
			}, true
		},
	})
	if err != nil {
		_ = sink.Close()
		_ = ledger.Close()
		return nil, fmt.Errorf("模型治理层装配失败: %w", err)
	}
	g.Provider = gov
	wireAdmission(g)
	hubsvc.SetProviderMetered(gov.Metered)
	return g, nil
}

// wireAdmission 把准入钩子与租约归还接到 hubsvc 的唯一检查点上。
func wireAdmission(g *Governance) {
	hubsvc.SetAdmission(func(req hubsvc.AdmitRequest) (*hubsvc.TurnLease, error) {
		lease, err := g.Gate.Check(admission.Request{
			SessionID: req.SessionID, UserID: req.UserID, IntentID: req.IntentID,
			TurnID: req.TurnID, SceneRef: req.SceneRef,
		})
		if err != nil {
			var rej *admission.Reject
			if errors.As(err, &rej) {
				return nil, &hubsvc.AdmitReject{Code: rej.Code, Reason: rej.Reason, Detail: rej.Detail}
			}
			return nil, &hubsvc.AdmitReject{Code: hubsvc.CodeCapabilityUnavailable, Reason: admission.ReasonNoSlot, Detail: err.Error()}
		}
		return &hubsvc.TurnLease{
			ID: lease.ID, TurnID: lease.TurnID, IntentID: lease.IntentID,
			SessionID: lease.SessionID, UserID: lease.UserID,
			SlotID: lease.SlotID, SceneRef: lease.SceneRef, Expires: lease.Expires,
		}, nil
	})
	hubsvc.SetLeaseRelease(func(l *hubsvc.TurnLease) {
		if l == nil {
			return
		}
		g.Gate.Release(&admission.Lease{
			ID: l.ID, TurnID: l.TurnID, SessionID: l.SessionID, SlotID: l.SlotID,
		})
	})
}

// meterEvidence 把计量索引读成「键 → 金额」的证据函数。
//
// 只认摘要：`cost/meter` 不存调用正文，摘要（turn_id + provider + call_index）是
// 唯一能把预占与计量行连起来的稳定口径，与 modelgw.MeterDigest 同一实现。
func meterEvidence(dataDir string) func(reservation.Key) (float64, bool) {
	raw, err := os.ReadFile(filepath.Join(dataDir, "meters.ndjson"))
	if err != nil {
		return func(reservation.Key) (float64, bool) { return 0, false }
	}
	byDigest := map[string]float64{}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev struct {
			Digest string  `json:"digest"`
			Amount float64 `json:"amount"`
		}
		if json.Unmarshal(line, &ev) != nil || ev.Digest == "" {
			continue
		}
		byDigest[ev.Digest] = ev.Amount
	}
	return func(k reservation.Key) (float64, bool) {
		a, ok := byDigest[modelgw.MeterDigest(k.TurnID, k.Provider, k.CallIndex)]
		return a, ok
	}
}
