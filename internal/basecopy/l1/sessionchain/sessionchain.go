// Package sessionchain 是"结果帧链"的**单点定义**：Hub 与 Node 各自按同一条链
// 折叠自己发出/收到的 `result` 帧，得到的链头与状态摘要必须逐字相等。
//
// 为什么需要它（Q-P19-6 的接线前提）：`internal/l1/snapcatchup` 的 `Resolve` 判的是
// "同一事件链上的位置与状态摘要"——之前端侧没有同源链、Hub 也没在线上暴露帧级摘要，
// 直接接线等于拿帧序号冒充链位置。本包就是把"什么算一条链"补上：
//
//	链上每一格 = 一帧 `result`；格号 = 该帧的 `seq`；格摘要 = 该帧**载荷**的 JCS 摘要。
//
// 三条口径：
//  1. **两侧同源**：折叠算法只用 `snapcatchup.Fold`（`acc ─seq─hash→ acc'`），不在本包再写一套，
//     也不允许任一侧"自己算一个差不多"的摘要。
//  2. **只折 `result` 帧**：`ping`/`pong`/`rekey`/`control` 与握手四帧不进链。它们不携带回合
//     事实，折进去只会让"两侧都看到同一批心跳"变成一条续连判据——那不是我们要判的东西，
//     而且心跳帧数取决于时序，会让同一会话在两侧折出不同链。
//  3. **空链取 genesis**：`Seq=0` 时 `Hash` 必须是空链头摘要、`State` 必须是空状态摘要
//     （`snapcatchup` 的 `validate` 会核这两条，本包不另立值）。
package sessionchain

import (
	"errors"
	"fmt"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/eventchain"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/snapcatchup"
)

// ErrSeqRegression 表示要折入的帧 `seq` 没有严格大于链头位置。
//
// 为什么这是一个**错误**而不是"跳过"（`A14`/`D-212`）：链的状态摘要是按折叠顺序累计的，
// 同一批帧换个顺序折进去就得到另一个 `seen_state`。Hub 按分配序折、Node 按到达序折，
// 一旦写队列的提交序与编码序相反，两侧就会悄悄分叉——而两边都不报错，只在下次续连被
// 判 `chain_gap`。拒折 + 留一条降级事实，至少让"为什么突然续不上"有据可查。
var ErrSeqRegression = errors.New("sessionchain: 帧 seq 未严格递增")

// Head 是一条结果帧链的位置与累计状态。
type Head struct {
	// Seq 是已折入的最后一帧的 `seq`（0 表示空链）。
	Seq uint32
	// Hash 是最后一帧载荷的摘要（空链取 `eventchain.GenesisDigest()`）。
	Hash string
	// State 是逐格折叠后的状态摘要（空链取 `snapcatchup.GenesisState()`）。
	State string
}

// Genesis 返回空链头。
func Genesis() Head {
	return Head{Hash: eventchain.GenesisDigest(), State: snapcatchup.GenesisState()}
}

// Fold 把一帧 `result` 折进链：`Hash` 是该帧载荷的 JCS 摘要，`State` 是累计状态。
//
// 返回的 `Head` 可直接上报（线上字段 `seen_seq`/`seen_hash`/`seen_state`）。
// 摘要算不出来（载荷无法规范化）时返回错误且**不改动**原链——宁可拒绝上报，也不要
// 让一条"半折"的链去参与续连判定。
func (h Head) Fold(seq uint32, body map[string]any) (Head, error) {
	if seq == 0 {
		return Head{}, fmt.Errorf("sessionchain: 帧 seq 不得为 0（0 是空链位置）")
	}
	// `A14`（`D-212`）：只折**严格递增**的 seq。回退或重复意味着"到达序 ≠ 分配序"，
	// 折进去会让两侧状态摘要按各自看到的顺序分叉。宁可让链停在原位（下次续连全握手），
	// 也不要带着一个说不出理由的状态摘要去参与续连判定。
	if h.Seq > 0 && seq <= h.Seq {
		return Head{}, fmt.Errorf("%w：seq=%d ≤ 链头 %d", ErrSeqRegression, seq, h.Seq)
	}
	dg, err := audit.PayloadDigest(body)
	if err != nil {
		return Head{}, fmt.Errorf("sessionchain: 帧载荷摘要失败: %w", err)
	}
	state := snapcatchup.Fold(h.State, uint64(seq), dg)
	if state == "" {
		return Head{}, fmt.Errorf("sessionchain: 状态折叠失败（seq=%d）", seq)
	}
	return Head{Seq: seq, Hash: dg, State: state}, nil
}

// Same 判两条链头是否逐字相等（位置、格摘要、累计状态三项都要等）。
func (h Head) Same(o Head) bool {
	return h.Seq == o.Seq && h.Hash == o.Hash && h.State == o.State
}

// Complete 判链头是否是"可上报"的完整值：位置与两项摘要都非空。
func (h Head) Complete() bool { return h.Seq > 0 && h.Hash != "" && h.State != "" }
