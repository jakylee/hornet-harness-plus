package rekey

// sealer.go 把 `Manager` 的代次接到帧层：产出"知道自己用哪一代密钥"的 `Sealer`。
//
// 为什么要这一层：`wire.EncodeSealed` 必须把 `kid` 填进 nonce，而 `kid` 与密钥
// 必须同源（见 `wire.KidSealer` 的注释）。让 `Manager` 直接暴露 `framecodec.Sealer`
// 会让调用方有两个东西要一起传（sealer 与 kid），漏一个就出"用新钥盖旧 kid"。
// 这里把它们合成一个值：**拿到 sealer 就等于拿到代次**。
//
// **MAC 不分方向**：§14.1.1 的密钥用途映射只有一条 `k_mac`（`k_aead_c2s`/`k_aead_s2c`
// 才是按方向分的，属 `APP_ENCRYPTED=1` 路径）。生产链路的帧走 `APP_SIGNED`，
// 所以本文件只用 `k_mac`；带方向的那条路留在 `Manager.Seal/Open`（AEAD）里不动。

import (
	"fmt"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/kdf"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/framecodec"
)

// Sealed 是一代密钥的帧封装器；实现 `wire.KidSealer`（`KID() uint32`）。
//
// 用值类型而不是指针：它只包一层接口与一个整数，值拷贝比指针解引用更省，
// 且不会出现"两个 turnLoop 共享同一个可变 sealer"的别名问题。
type Sealed struct {
	framecodec.Sealer
	kid uint32
}

// KID 返回本 sealer 对应的密钥代次（§14.1.1 `kid`）。
func (s Sealed) KID() uint32 { return s.kid }

// Wrap 把一代已派生好的密钥包成 Sealer（不经过 `Manager`）。
//
// 用途：连接刚建立、`Manager` 还没接管的窗口期（`Adopt` 之前）就要能封帧。
// 有了它，`turnLoop` 的 `sealer` 字段在生命周期里始终有值，不必为"初始化前"写分支。
func Wrap(k kdf.Keys) Sealed {
	return Sealed{Sealer: framecodec.NewHMACSealer(k.MAC), kid: k.KID}
}

// Sealer 返回**当前代**的 MAC 封装器。
func (m *Manager) Sealer() (Sealed, error) {
	if !m.ready {
		return Sealed{}, ErrNotReady
	}
	return m.SealerFor(m.cur.KID)
}

// SealerFor 返回指定**代次**的封装器，只接受"当前代"与"上一代"。
//
// 两代是 §14.1.1 的上限（"接收方按 `kid` 短暂双窗口并存，最多 2 个"），不是实现取舍：
// 再往前保留会让"密钥轮换"退化成"密钥堆叠"，前向保密的意义随之消失。
func (m *Manager) SealerFor(kid uint32) (Sealed, error) {
	if !m.ready {
		return Sealed{}, ErrNotReady
	}
	if kid == m.cur.KID {
		return Wrap(m.cur), nil
	}
	if m.prev != nil && kid == m.prev.KID {
		return Wrap(*m.prev), nil
	}
	return Sealed{}, fmt.Errorf("%w：kid=%d 不在双窗口内（当前 %d）", ErrRekeyInvalid, kid, m.cur.KID)
}

// Accepts 报告某代次是否仍可解（当前代或上一代）。
//
// 单独给出这个判据而不是让调用方自己比 `KID()`：`turnLoop` 在收帧路径上要先回答
// "这个 kid 我认不认"，再决定用哪把钥匙——两个问题合成一个函数，少一处比较口径。
func (m *Manager) Accepts(kid uint32) bool {
	if !m.ready {
		return false
	}
	if kid == m.cur.KID {
		return true
	}
	return m.prev != nil && kid == m.prev.KID
}

// Adopt 接管一代**已派生好**的密钥，不重新派生。
//
// 为什么需要它：两侧在握手尾声都已用 `kdf.Derive(transcript, shared, 0)` 算出了
// kid=0 的三条钥匙。若这里再调 `Init(shared)`，同一代会被派生两遍——结果相同，
// 但"谁算的"变成两处，一旦 `kdf` 口径变更就会出现两份实现只改一处。
// `Adopt` 让 `Manager` 只是**接管**，不重新计算。
func (m *Manager) Adopt(k kdf.Keys) {
	m.cur, m.prev, m.ready = k, nil, true
}
