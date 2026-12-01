package wire

// heartbeat.go 只做一件事：把 `heartbeat.Payload` 装进认证控制帧、再装回来。
//
// 口径全部来自定义处，本文件不复述任何阈值或间隔：
//   - 通道：`control`（`ChanControl`），永不背压、不压缩（《权威方案》§14.1/§14.2）；
//   - `kind = 1`（control），`flags = APP_SIGNED`，`nonce = seq‖kid‖sid_tag`；
//   - 载荷字段与 `heartbeat.Payload` 逐字一致，本层不改名、不补默认值。
//
// 不做的事：不判是否超时、不判漂移、不改会话状态——那是 `hubsvc` 与
// `heartbeat.Tracker` 的职责，wire 层只搬运。

import (
	"encoding/json"
	"fmt"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/heartbeat"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/framecodec"
)

// 心跳消息名（信封里的 `type`）。
const (
	TypePing = heartbeat.KindPing
	TypePong = heartbeat.KindPong
)

// ChanControl 是控制面的通道编号（§14.2 四通道里的 `control`）。
const ChanControl uint8 = 1

// HeartbeatBody 把 `heartbeat.Payload` 展开成信封 body。
//
// 逐字段手写而不走 `json.Marshal` 再解析：后者会把 `uint64`/`int64` 变成
// `float64`，`epoch` 与 `server_time` 一旦超过 2^53 就会静默失真。
func HeartbeatBody(p heartbeat.Payload) map[string]any {
	m := map[string]any{
		"kind":             p.Kind,
		"seq_hint":         p.SeqHint,
		"ts_mono":          p.TsMono,
		"composition_root": p.CompositionRoot,
		"contract_root":    p.ContractRoot,
		"scene_digest":     p.SceneDigest,
		"epoch":            p.Epoch,
		"status":           p.Status,
	}
	if p.ServerTime != 0 {
		m["server_time"] = p.ServerTime
	}
	if p.BudgetDigest != "" {
		m["budget_digest"] = p.BudgetDigest
	}
	if p.CapabilityDigest != "" {
		m["capability_digest"] = p.CapabilityDigest
	}
	return m
}

// ParseHeartbeat 把信封 body 读回 `heartbeat.Payload`。
//
// 只做类型搬运；必填项与 `status` 合法性交给 `Payload.Validate`，
// 避免同一规则在两层各写一遍。
func ParseHeartbeat(body map[string]any) (heartbeat.Payload, error) {
	var p heartbeat.Payload
	raw, err := json.Marshal(body)
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, fmt.Errorf("wire: 心跳载荷字段类型不符：%w", err)
	}
	return p, nil
}

// IsHeartbeat 判断信封消息名是否心跳。
func IsHeartbeat(typ string) bool {
	return typ == TypePing || typ == TypePong
}

// EncodeHeartbeat 组一帧心跳（`kind=control`、`flags=APP_SIGNED`）。
func EncodeHeartbeat(p heartbeat.Payload, seq uint32, sidTag [4]byte, sealer framecodec.Sealer) ([]byte, error) {
	return EncodeSealed(KindControl, seq, ChanControl, p.Kind, HeartbeatBody(p), sidTag, sealer)
}
