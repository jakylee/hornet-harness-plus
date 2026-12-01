package wire

// wire.go 把"一条连接上怎么搬消息"这件事固定下来：控制帧 + 单层信封。
//
// 为什么要有这一层：`hello/challenge/auth/welcome` 与契约五步在 §5–§7 已定义了
// 字段，但没规定"怎么放在帧里"。本层只补传输事实，不改任何消息字段：
//
//	payload = JCS({"type": <消息名>, "body": <§5–§7 定义的消息>})
//
// 信封（`type`/`body`）不参与签名——签名输入的 `parts` 一律是 `body` 里的原始
// 消息，执行签名的一方与验签的一方拿到的都是同一份 map，不存在"连信封一起签、
// 对端按 body 验"的错位。
//
// 帧：`framecodec` 的明文帧（`flags=0`、无 tag）。握手期还没有会话密钥，加密帧
// 在这里必然不可用；把明文范围限定在"握手四条消息 + 契约五步"是 P13.2 的边界，
// P13.3 的 `intent/result` 必须带密钥（否则明文上限就成了契约漏洞）。
//
// 两个实现口径在此显式登记（定义处尚无取值，登记在 `.agentmemory/open-questions.md`）：
//   - `KindControl = 1`：§14.1 只给了 `kind` 字节的位置，没给枚举值。本层取 1 表示
//     "控制面消息"，其余取值不与任何实现冲突。
//   - 信封形状：§5–§7 的消息不带 `type`（向量里可验证），故类型只能由传输层携带。

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/framecodec"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// 消息名。逐字取 §6.2–§6.4 与 §7.2 的消息名，不改写、不缩写。
const (
	TypeHello     = "hello"
	TypeChallenge = "challenge"
	TypeAuth      = "auth"
	TypeWelcome   = "welcome"

	// TypeError 是"只有一个码、没有细节"的失败回执。§14.3 定义的是错误码，
	// 不是消息；回执的形状属于传输层。P13.2 用它承载 `AUTH_FAILED`。
	TypeError = "error"

	TypeContractOpen  = "contract/open"
	TypeContractOffer = "contract/offer"
	TypeContractPlan  = "contract/plan"
	TypeContractAck   = "contract/ack"
	TypeContractReady = "contract/ready"
)

// KindControl 是控制面帧的 `kind` 字节取值（见文件头"实现口径"）。
const KindControl uint8 = 1

// MaxBody 是单条消息体的上限：帧载荷 1MB 扣除信封开销后仍留足余量，因此取
// `framecodec.MaxPayload` 作为唯一上限，不在此处另立一个"消息上限"。
var ErrFrameKind = errors.New("wire: 不是控制面帧")
var ErrFrameFlags = errors.New("wire: 握手期不接受带认证/压缩位的帧")
var ErrEnvelope = errors.New("wire: 信封缺 type 或 body")

// HeaderTotal 是帧头总长（含 nonce），用作读取长度的固定起点。
const headerTotal = framecodec.HeaderLen

// Encode 把一条消息编成完整帧字节（明文）。
//
// `seq` 由调用方维护——它不进任何签名，只是帧序号，用于让对端能发现"少了一帧"。
func Encode(seq uint32, typ string, body map[string]any) ([]byte, error) {
	if typ == "" {
		return nil, fmt.Errorf("%w：消息名为空", ErrEnvelope)
	}
	if body == nil {
		return nil, fmt.Errorf("%w：body 为 nil", ErrEnvelope)
	}
	env := map[string]any{"type": typ, "body": body}
	payload, err := jcs.Canonicalize(env)
	if err != nil {
		return nil, err
	}
	if len(payload) > framecodec.MaxPayload {
		return nil, fmt.Errorf("wire: 消息体 %d 字节超过帧上限 %d", len(payload), framecodec.MaxPayload)
	}
	f := framecodec.Frame{}
	f.Ver = framecodec.Version
	f.Kind = KindControl
	f.Flags = 0
	f.Chan = 0
	f.Seq = seq
	f.PayloadLen = uint32(len(payload))
	f.Payload = payload
	return framecodec.Encode(f, nil)
}

// Decode 解一条完整帧字节，返回消息名与消息体。
//
// 数字用 `json.Number` 保留原文：握手签名是对 `JCS(body)` 求的，若把 `epoch: 1`
// 解成 float64 再规范化，取值虽同、形态可能不同，验签会出现"看起来一样却验不过"。
func Decode(raw []byte) (string, map[string]any, error) {
	f, err := framecodec.Decode(raw, nil)
	if err != nil {
		return "", nil, err
	}
	if f.Kind != KindControl {
		return "", nil, fmt.Errorf("%w：kind=%d", ErrFrameKind, f.Kind)
	}
	if f.Flags != 0 {
		return "", nil, fmt.Errorf("%w：flags=%d", ErrFrameFlags, f.Flags)
	}
	dec := json.NewDecoder(bytes.NewReader(f.Payload))
	dec.UseNumber()
	var env map[string]any
	if err := dec.Decode(&env); err != nil {
		return "", nil, fmt.Errorf("wire: 信封不是对象：%w", err)
	}
	typ, _ := env["type"].(string)
	body, ok := env["body"].(map[string]any)
	if typ == "" || !ok {
		return "", nil, ErrEnvelope
	}
	return typ, body, nil
}

// ReadMessage 从连接上读一帧并解开。
//
// 先读固定头部、再按声明的 `payload_len` 读剩余字节：一次性读到 EOF 会让
// "半包"被当成"坏包"，而半包在网络上是常态，必须能被区分并继续等。
func ReadMessage(r io.Reader) (string, map[string]any, error) {
	head := make([]byte, headerTotal)
	if _, err := io.ReadFull(r, head); err != nil {
		return "", nil, err
	}
	if string(head[0:4]) != framecodec.Magic {
		return "", nil, framecodec.ErrMagic
	}
	if head[4] != framecodec.Version {
		return "", nil, framecodec.ErrVersion
	}
	if head[6] != 0 {
		return "", nil, fmt.Errorf("%w：flags=%d", ErrFrameFlags, head[6])
	}
	plen := binary.BigEndian.Uint32(head[16:20])
	if plen > framecodec.MaxPayload {
		return "", nil, framecodec.ErrPayloadTooLarge
	}
	rest := make([]byte, int(plen)+framecodec.TagLen)
	if _, err := io.ReadFull(r, rest); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return "", nil, framecodec.ErrPayloadLen
		}
		return "", nil, err
	}
	return Decode(append(head, rest...))
}

// WriteMessage 编码并写出，返回本次用的帧序号（调用方据此递增自己的计数器）。
func WriteMessage(w io.Writer, seq uint32, typ string, body map[string]any) error {
	b, err := Encode(seq, typ, body)
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}
