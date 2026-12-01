package hubsvc

// contract.go 是握手之后的契约五步（§7.2），只在本轮做到 `ready`。
//
// 三件事固定下来：
//   - 顺序：open → offer → plan → ack → ready，缺一步或乱序即拒（`contractfsm` 判定）；
//   - `contract/ready` **先落审计、再迁状态**：落盘失败则不迁，连接按失败处理——这是
//     I6 的 fail-closed；反过来就会留下"能力面已生效但链上没有记录"的会话；
//   - `session_contract_root` 在 open 时确定，之后每一步都不得变（变了就是"签的不是同一份契约"）。
//
// 本步不下发用户能力面：`granted_caps_by_user` / `effective_caps_map` 为空，用户身份属
// 逐 intent 自证（I-USER，P15），P13.2 不能凭空造一个 user。

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/capability"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/contractexchange"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/contractfsm"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

// ContractPolicyP13 是 P13.2 使用的兼容策略。
//
// 为什么不用 strict：strict 下"存在 unknown 即断链"，而 P13.2 两侧目录都是空的，
// 空目录必然产生 unknown——用它会让第一步就永远到不了 ready。
const ContractPolicyP13 contractexchange.Policy = contractexchange.PolicyCompat

// ReadyReconcileHint 是 `contract/ready.next_reconcile_hint` 的取值：**检测即记录**。
//
// S32 决定不补 `contract/reconcile` 消息（新增消息名就是改字节面），所以这条提示不得
// 承诺任何"重发契约"的动作。它现在只说本系统真正会做的事：心跳里检测漂移、落
// `contract/drift-detected`，供人事后对账或重新握手（重新握手 = 新会话，不是本会话内重对齐）。
const ReadyReconcileHint = "检测即记录：心跳只检测漂移并落 contract/drift-detected，本会话不重发契约（S32）"

// runContract 跑完五步；成功返回 nil 且会话迁到 ready。
//
// `nodePub` 是注册表里的公钥（不是 hello 自称的那一把）：`contract/ack` 的回签用它验，
// 与握手 `auth` 用的是同一把把，否则"回签"就成了自证。
func (a *Authenticator) runContract(conn net.Conn, seq *uint32, sess *Session, nodePub ed25519.PublicKey) error {
	m := contractfsm.New()
	root, err := wire.ContractRoot(a.visibleCaps)
	if err != nil {
		return err
	}

	open := wire.OpenBody(sess.ID(), a.sceneRef, ContractPolicyP13, wire.EmptyCatalogDigest(), nil)
	if err := wire.Validate(wire.TypeContractOpen, open); err != nil {
		return err
	}
	if _, err := m.Fire(contractfsm.EvOpen); err != nil {
		return err
	}
	if err := sendStep(conn, seq, wire.TypeContractOpen, open); err != nil {
		return err
	}

	_, offer, err := readStep(conn, wire.TypeContractOffer)
	if err != nil {
		return err
	}
	if err := wire.Validate(wire.TypeContractOffer, offer); err != nil {
		return err
	}
	// P14.3：node_caps 是 render plan 的输入。形状不合法即拒——"声明错的能力清单"
	// 会让后续每个回合的决策都建立在假事实上。
	caps, err := nodeCapsOf(offer)
	if err != nil {
		return err
	}
	if err := capability.ValidateAll(caps); err != nil {
		return fmt.Errorf("contract/offer.node_caps 不合法：%w", err)
	}
	sess.SetNodeCaps(caps)

	// T13（S33）：授予面在 `plan` 里回给端侧——`push` 取"场景 allow ∩ 设备声明"，
	// `visible_caps` 仍是场景可见面（两者语义不同：前者是"这台设备被允许做什么"，
	// 后者是"本场景有哪些能力可用"）。`granted_caps_by_user` 仍为空：契约五步发生在
	// 用户自证之前，这里没有用户可写（见 grant.go 第 1 条边界）。
	grant := computeGrant(a.grantAllow, caps, a.observeAllowed, a.observeCap)
	plan := wire.PlanBody(contractexchange.VerdictCompatible,
		capsAny(grant.Granted), nil, nil, nil, capsAny(a.visibleCaps), nil)
	if err := wire.Validate(wire.TypeContractPlan, plan); err != nil {
		return err
	}
	if err := sendStep(conn, seq, wire.TypeContractPlan, plan); err != nil {
		return err
	}

	_, ack, err := readStep(conn, wire.TypeContractAck)
	if err != nil {
		return err
	}
	if err := wire.Validate(wire.TypeContractAck, ack); err != nil {
		return err
	}
	if acc, _ := ack["accepted"].(bool); !acc {
		return fmt.Errorf("node 拒绝契约 plan（accepted=false）")
	}
	if got, _ := ack["session_contract_root"].(string); got != root {
		return fmt.Errorf("ack 的 session_contract_root 与 open 不一致")
	}
	sig, _ := ack["sig"].(string)
	if err := wire.VerifyAck(nodePub, true, root, sig); err != nil {
		return fmt.Errorf("ack 回签不成立：%w", err)
	}
	if _, err := m.Fire(contractfsm.EvAck); err != nil {
		return err
	}
	if !m.CanReady() {
		return fmt.Errorf("契约状态机拒绝迁移到 ready")
	}

	// 先落盘：没有这条审计就不迁状态，也就不发 ready。
	//
	// T14：`contract/ready` 的 payload 增 `node_caps_digest` 与 `node_caps_count`——
	// **端侧声明的能力清单必须在链上有可复算的锚点**，否则事后只能从运行日志或内存
	// 里回答"这台设备当时说自己会做什么"。摘要按 `capability.Digest(nodePub, caps)` 复算，
	// 与 hello 的 `capability_digest` 同一算法：两者对不上就说明"声明在传输中被改过"。
	fields := map[string]any{
		"session_contract_root": root,
		"visible_caps":          a.visibleCaps,
		"policy":                string(ContractPolicyP13),
		"node_caps_count":       len(caps),
		// T13：授予面落链——"这台设备被允许做什么"必须在链上可复算，
		// 否则事后只能从内存或运行日志回答，且无法与 `node_caps` 对照。
		"granted_caps":    grant.Granted,
		"granted_source":  GrantSourceSceneAllowCapNodeDeclare,
		"observe_granted": grant.Observe,
		"grant_denied":    grant.Denied,
	}
	if pub := sess.NodePub(); len(pub) > 0 {
		if dg, derr := capability.Digest(hex.EncodeToString(pub), caps); derr == nil {
			fields["node_caps_digest"] = dg
			// T17：同一次算定，记到会话上——心跳 `capability_digest` 的比对基准只能是
			// 「Hub 在 offer 时记下的这一份」，重算或另取一处会让两条事实对不上。
			sess.SetNodeCapsDigest(dg)
		}
		// 摘要算不出来不算致命（形状已由 ValidateAll 验过），但要留痕，别让链上
		// 出现"有声明、无锚点"的记录。
		if _, ok := fields["node_caps_digest"]; !ok {
			a.note(sess, "node_caps_digest_failed", map[string]any{"caps_count": len(caps)})
		}
	}
	// 未授予项同时进运行日志：链上只留"哪些没给、为什么"，运维要看到完整清单
	// （尤其旁观被拒时，需要一眼看出是"角色未允许"还是"这条能力不在 allow 里"）。
	sess.SetGrant(grant.Granted, grant.Observe)
	if len(grant.Denied) > 0 {
		a.note(sess, "grant_denied", map[string]any{"items": grant.Denied})
	}
	a.event(audit.TypeContractReady, "hub", sess.ID(), "", fields)
	if a.audit != nil && a.audit.Degraded() {
		return fmt.Errorf("%w：审计链 degraded，拒绝迁移到 ready", audit.ErrAuditDegraded)
	}
	if _, err := m.Fire(contractfsm.EvReady); err != nil {
		return err
	}

	// F-07：会话索引必须在发出 `contract/ready` **之前**写成功。
	//
	// 顺序不是风格问题：先发 ready 再写索引，一旦写失败客户端已经认为会话就绪，
	// 链上却没有这条记录——这就是规划阶段 1 出口要排除的「索引 Sync 失败仍对外可写」。
	// 先写后发则失败时客户端只会看到连接断开，重连后会重新落一条，不会留下假就绪。
	if a.sessions != nil {
		id, name := sess.Device()
		if err := a.sessions.Append(SessionRecord{
			Session: sess.ID(),
			NodeID:  id,
			Device:  name,
			Remote:  sess.Remote(),
			Root:    root,
			ReadyAt: nowMs(),
			HubFP:   a.hubFP,
		}); err != nil {
			a.note(sess, "session_index_failed", map[string]any{"err": err.Error()})
			return fmt.Errorf("会话索引写入失败: %w", err)
		}
	}

	// T17（S32/D-163）：`next_reconcile_hint` **不再承诺一条重对账消息**。
	//
	// 消息闭集里没有 `contract/reconcile`（S32 决定不补），所以这里的话只能说到做得到的
	// 那一步：漂移在心跳里检测、落 `contract/drift-detected` 供对账查询，本会话不重发契约。
	// 留旧文案（"按心跳重协商"）等于把一个不存在的动作写进契约，运维会照它去等消息。
	ready := wire.ReadyBody(root, capsAny(a.visibleCaps), nil, nil, 3600, ReadyReconcileHint)
	if err := wire.Validate(wire.TypeContractReady, ready); err != nil {
		return err
	}
	if err := sendStep(conn, seq, wire.TypeContractReady, ready); err != nil {
		return err
	}
	if err := sess.Transition(StateReady); err != nil {
		return err
	}
	return nil
}

func sendStep(conn net.Conn, seq *uint32, typ string, body map[string]any) error {
	*seq++
	return wire.WriteMessage(conn, *seq, typ, body)
}

func readStep(conn net.Conn, want string) (string, map[string]any, error) {
	typ, body, err := wire.ReadMessage(conn)
	if err != nil {
		return "", nil, err
	}
	if typ != want {
		return typ, nil, fmt.Errorf("期待 %s，实得 %s", want, typ)
	}
	return typ, body, nil
}

func capsAny(caps []string) []any {
	out := make([]any, 0, len(caps))
	for _, c := range caps {
		out = append(out, c)
	}
	return out
}

// nodeCapsOf 把 `contract/offer.node_caps` 解成能力清单。
//
// 逐项走 JSON 往返（而不是手抄字段）：能力结构只有一处定义，解包也必须用它；
// 手抄字段会在新增字段时悄悄丢值，而"丢字段的能力声明"与"没有这条声明"无法区分。
func nodeCapsOf(offer map[string]any) ([]capability.Capability, error) {
	raw, ok := offer["node_caps"].([]any)
	if !ok || len(raw) == 0 {
		return nil, nil
	}
	blob, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("node_caps 不可序列化：%w", err)
	}
	var caps []capability.Capability
	if err := json.Unmarshal(blob, &caps); err != nil {
		return nil, fmt.Errorf("node_caps 不可解：%w", err)
	}
	return caps, nil
}
