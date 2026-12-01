package wire

// sealed.go 是"带会话密钥的帧"的共同底座：业务帧（`kind=0`）与心跳（`kind=1`）
// 都走它——两者只在 `kind`、通道与信封里的消息名上不同。
//
// 为什么不分两套编解码：§14.1 只定义了一套帧头与 nonce 布局，分叉实现会让
// "同一个 seq 在两条路径上编号不一致"这类错误无法被单点发现。

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/framecodec"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// KidSealer 是"知道自己用哪一代密钥"的 Sealer（§14.1.1 `kid`）。
//
// 为什么把 `kid` 挂在 Sealer 上而不是做成 `EncodeSealed` 的第九个参数：帧的 nonce
// 是由 `seq‖kid‖sid_tag` 组装的，而 sealer 恰恰就是那一代的密钥——两者必须同源，
// 分开传就会出现"用新代密钥、盖旧代 kid"这种解不开却查不出的错。
// 这样既有的调用点（`EncodeApp`/`EncodeHeartbeat`）一行都不用改。
type KidSealer interface {
	framecodec.Sealer
	// KID 返回本 sealer 对应的密钥代次。
	KID() uint32
}

// ErrKidUnexpected 表示帧上带的 `kid` 不是本连接当前可解的代次（`PROTO_REKEY_INVALID`）。
var ErrKidUnexpected = errors.New("wire: 帧的 kid 超出本连接可解代次（PROTO_REKEY_INVALID）")

// kidOf 从 sealer 取代次；不实现 `KidSealer` 的一律按 `kid=0`（历史路径）。
func kidOf(s framecodec.Sealer) uint32 {
	if ks, ok := s.(KidSealer); ok {
		return ks.KID()
	}
	return 0
}

// EncodeSealed 组一帧带 MAC 的帧（`flags=APP_SIGNED`）。
//
// `kind` 取 `KindApp`（业务）或 `KindControl`（心跳/rekey 等控制面）；
// 调用方必须显式给，不设默认值——默认值会让"忘了改 kind"变成静默错误。
//
// `nonce` 里的 `kid` 取自 sealer（`KidSealer`）；普通 `Sealer` 视为 `kid=0`。
func EncodeSealed(kind uint8, seq uint32, chanID uint8, typ string, body map[string]any, sidTag [4]byte, sealer framecodec.Sealer) ([]byte, error) {
	if typ == "" || body == nil {
		return nil, fmt.Errorf("%w：消息名或 body 为空", ErrEnvelope)
	}
	if sealer == nil {
		return nil, fmt.Errorf("%w：带会话密钥的帧必须给 Sealer", ErrAppFrame)
	}
	if kind != KindApp && kind != KindControl {
		return nil, fmt.Errorf("%w：kind=%d", ErrAppFrame, kind)
	}
	payload, err := jcs.Canonicalize(map[string]any{"type": typ, "body": body})
	if err != nil {
		return nil, err
	}
	if len(payload) > framecodec.MaxPayload {
		return nil, fmt.Errorf("wire: 消息 %d 字节超过帧上限 %d", len(payload), framecodec.MaxPayload)
	}
	f := framecodec.Frame{Header: framecodec.Header{
		Ver:    framecodec.Version,
		Kind:   kind,
		Flags:  framecodec.FlagAppSigned,
		Chan:   chanID,
		Seq:    seq,
		SidTag: sidTag,
		Nonce:  framecodec.BuildNonce(seq, kidOf(sealer), sidTag),
	}}
	f.Payload = payload
	return framecodec.Encode(f, sealer)
}

// ReadSealed 读一帧带 MAC 的帧；`kindOK` 决定哪些 `kind` 可接受。
//
// 返回整帧：调用方要核对 `seq`/`sid_tag`/`chan`，这些都在头部。
//
// 本函数只接受 `kid=0`：它是不启用 rekey 的连接（含所有历史调用点与单测）的入口。
// 帧上出现非 0 的 `kid` 说明对端已经切代而我们没跟上，静默用 0 代密钥去解只会得到
// "认证失败"这种查不出原因的错误——所以在选密钥之前就按协议违例拒掉。
func ReadSealed(r io.Reader, sealer framecodec.Sealer, kindOK func(uint8) bool) (framecodec.Frame, error) {
	return ReadSealedKID(r, func(kid uint32) (framecodec.Sealer, error) {
		if kid != 0 {
			return nil, fmt.Errorf("%w：帧 kid=%d，本连接只接受 0", ErrKidUnexpected, kid)
		}
		return sealer, nil
	}, kindOK)
}

// ReadSealedKID 是 `ReadSealed` 的多代次版本：先读头、从 nonce 取 `kid`，再让调用方
// 按代次给出 sealer（§14.1.1「接收方按 `kid` 短暂双窗口并存，最多 2 个」）。
//
// 为什么先读头再取 sealer：`kid` 就在非认证区（`nonce[4:8]`），不先拿到它就无法
// 决定用哪一代密钥；而它是否可信由随后的认证标签回答——改 `kid` 只会让解封失败，
// 不会伪造出可接受的帧（`kid` 参与 nonce，故参与 GCM/MAC 的实际运算）。
func ReadSealedKID(r io.Reader, pick func(kid uint32) (framecodec.Sealer, error), kindOK func(uint8) bool) (framecodec.Frame, error) {
	if pick == nil {
		return framecodec.Frame{}, fmt.Errorf("%w：缺 sealer 选择器", ErrAppFrame)
	}
	head := make([]byte, framecodec.HeaderLen)
	if _, err := io.ReadFull(r, head); err != nil {
		return framecodec.Frame{}, err
	}
	if string(head[0:4]) != framecodec.Magic {
		return framecodec.Frame{}, framecodec.ErrMagic
	}
	if head[4] != framecodec.Version {
		return framecodec.Frame{}, framecodec.ErrVersion
	}
	if !kindOK(head[5]) {
		return framecodec.Frame{}, fmt.Errorf("%w：kind=%d", ErrAppFrame, head[5])
	}
	if head[6] != framecodec.FlagAppSigned {
		return framecodec.Frame{}, fmt.Errorf("%w：flags=%d", ErrAppFrame, head[6])
	}
	plen := binary.BigEndian.Uint32(head[16:20])
	if plen > framecodec.MaxPayload {
		return framecodec.Frame{}, framecodec.ErrPayloadTooLarge
	}
	// nonce = seq(4)‖kid(4)‖sid_tag(4)，偏移 20 起。
	kid := binary.BigEndian.Uint32(head[24:28])
	sealer, err := pick(kid)
	if err != nil {
		return framecodec.Frame{}, err
	}
	if sealer == nil {
		return framecodec.Frame{}, fmt.Errorf("%w：kid=%d 无可用密钥", ErrKidUnexpected, kid)
	}
	rest := make([]byte, int(plen)+framecodec.TagLen)
	if _, err := io.ReadFull(r, rest); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return framecodec.Frame{}, framecodec.ErrPayloadLen
		}
		return framecodec.Frame{}, err
	}
	return framecodec.Decode(append(head, rest...), sealer)
}
