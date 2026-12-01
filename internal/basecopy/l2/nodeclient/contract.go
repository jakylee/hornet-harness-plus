package nodeclient

// contract.go 是 Node 侧的契约五步应答：只回 `offer` 与 `ack`，其余三步由 Hub 下发。
//
// 客户端不做裁决，但**必须自己算根**：`session_contract_root` 用与 Hub 同一函数
// `wire.ContractRoot(visible_caps)` 现算——两侧算法只有一处实现，避免"各算一遍、
// 差一个字节就永远 ack 不过"。根一旦算出，`ack.sig` 由设备私钥回签（§7.2 `hbs-ack`）。

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/capability"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/contractexchange"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/ecdh"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

func runContract(conn net.Conn, seq *uint32, res *Result, priv ed25519.PrivateKey, caps []capability.Capability) error {
	typ, open, err := wire.ReadMessage(conn)
	if err != nil {
		return fmt.Errorf("读 contract/open 失败：%w", err)
	}
	if typ == wire.TypeError {
		return refuseErr(open)
	}
	if typ != wire.TypeContractOpen {
		return fmt.Errorf("%w：期待 contract/open，实得 %s", ErrProtocol, typ)
	}
	if err := wire.Validate(wire.TypeContractOpen, open); err != nil {
		return err
	}

	nonce, err := randomHex(8)
	if err != nil {
		return err
	}
	offer := wire.OfferBody(wire.EmptyCatalogDigest(), nil, capsAny(caps), nonce)
	if err := wire.Validate(wire.TypeContractOffer, offer); err != nil {
		return err
	}
	*seq++
	if err := wire.WriteMessage(conn, *seq, wire.TypeContractOffer, offer); err != nil {
		return err
	}

	typ, plan, err := wire.ReadMessage(conn)
	if err != nil {
		return fmt.Errorf("读 contract/plan 失败：%w", err)
	}
	if typ != wire.TypeContractPlan {
		return fmt.Errorf("%w：期待 contract/plan，实得 %s", ErrProtocol, typ)
	}
	if err := wire.Validate(wire.TypeContractPlan, plan); err != nil {
		return err
	}
	if v, _ := plan["verdict"].(string); v != string(contractexchange.VerdictCompatible) {
		return fmt.Errorf("%w：plan 裁决为 %s（P13.2 只接受 compatible）", ErrProtocol, v)
	}
	// T13：授予面在 `plan.push` 里下发——端侧到这一步才**第一次知道自己被允许做什么**。
	// 只记录、不据此改动执行行为：授予面尚未成为强制点（H11 未闭），端侧拿它当
	// "可见事实"而不是"准入判决"，避免出现"两侧各判一次的假一致"。
	res.Granted = stringsOf(plan, "push")
	visible := capsOf(plan)
	root, err := wire.ContractRoot(visible)
	if err != nil {
		return err
	}
	sig, err := wire.SignAck(priv, true, root)
	if err != nil {
		return err
	}
	ack := wire.AckBody(true, sig, root)
	if err := wire.Validate(wire.TypeContractAck, ack); err != nil {
		return err
	}
	*seq++
	if err := wire.WriteMessage(conn, *seq, wire.TypeContractAck, ack); err != nil {
		return err
	}

	typ, ready, err := wire.ReadMessage(conn)
	if err != nil {
		return fmt.Errorf("读 contract/ready 失败：%w", err)
	}
	if typ != wire.TypeContractReady {
		return fmt.Errorf("%w：期待 contract/ready，实得 %s", ErrProtocol, typ)
	}
	if err := wire.Validate(wire.TypeContractReady, ready); err != nil {
		return err
	}
	if got, _ := ready["session_contract_root"].(string); got != root {
		return fmt.Errorf("%w：ready 的 session_contract_root 与 ack 不一致", ErrProtocol)
	}
	visible = capsOf(ready)
	res.Root = root
	res.VisibleCaps = visible
	// T17：把 Hub 承诺的 `next_reconcile_hint` 原样带回来——端侧要能证明"Hub 承诺了什么"，
	// 而不是只在文档里读一句标语。它不参与裁决，也不改任何行为。
	res.ReconcileHint, _ = ready["next_reconcile_hint"].(string)
	return nil
}

// capsAny 把能力清单转成消息里的 `[]any`。
func capsAny(caps []capability.Capability) []any {
	out := make([]any, 0, len(caps))
	for _, c := range caps {
		out = append(out, c)
	}
	return out
}

// capsOf 取消息里的 `visible_caps` 字符串数组；非字符串元素跳过而不是转成 "..."，
// 免得把"类型不对"悄悄变成"能力名不对"。
func capsOf(msg map[string]any) []string {
	out := []string{}
	if vs, ok := msg["visible_caps"].([]any); ok {
		for _, v := range vs {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

// stringsOf 取消息里某个字段的字符串数组（非字符串元素跳过，理由同 capsOf）。
func stringsOf(msg map[string]any, field string) []string {
	out := []string{}
	if vs, ok := msg[field].([]any); ok {
		for _, v := range vs {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func generateEph() (*ecdh.Pair, error) { return ecdh.Generate() }

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
