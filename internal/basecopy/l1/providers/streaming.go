package providers

// streaming.go 是 D-147 阶段 C 的接线层：把真实 LLM 的 SSE 流式增量接到回合编排。
//
// 设计：不动 `Provider`/`turn.Provider` 主接口——StreamingTurn 实现 `turn.Contextual`，
// Hub 经 `Runner.RunTurn` 照常调用。它内部：
//   - 优先对支持 `Streamer` 的主提供方调 `CompleteStream`，逐 delta 回调给 sink；
//   - 主提供方失败（超时/上游错/空回复）→ 回退到 backup 的 `Complete`，返回
//     `Fallback=true` + `FallbackReason`（与既有 Fallback 同口径，不把失败记成功）；
//   - 上下文维护复用 `Turn` 的每会话历史口径（20 条上限）。
//
// sink 由装配方注入（如 streamfanout 的扇出回调）；nil 时只累正文、不回调。

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/turn"
)

// DeltaSink 是流式增量的接收口（与 StreamSink 同签名，定义处收口在这里供 Hub 装配）。
type DeltaSink interface {
	OnDelta(delta string)
}

// StreamingTurn 把流式提供方接到 `turn.Contextual`。
type StreamingTurn struct {
	primary  Provider
	streamer Streamer
	backup   Provider
	timeout  time.Duration
	sink     DeltaSink

	mu      sync.Mutex
	history map[string][]Message
}

// NewStreamingTurn 构造；primary 必须支持 Streamer（否则流式无意义，直接拒），
// backup 必须能离线产出（echo），不依赖网络。
func NewStreamingTurn(primary Provider, backup Provider, timeout time.Duration, sink DeltaSink) (*StreamingTurn, error) {
	s, ok := primary.(Streamer)
	if !ok {
		return nil, errors.New("providers: 流式主提供方不支持 CompleteStream")
	}
	if backup == nil {
		return nil, errors.New("providers: 流式回退方为空")
	}
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &StreamingTurn{
		primary: primary, streamer: s, backup: backup, timeout: timeout,
		sink: sink, history: map[string][]Message{},
	}, nil
}

// ID 透传主提供方标识（与 Fallback.ID 同口径）。
func (s *StreamingTurn) ID() string { return s.primary.ID() }

// Provide 兼容只认 Provider 的装配路径。
func (s *StreamingTurn) Provide(text string) (string, error) {
	rep, err := s.ProvideTurn(turn.Meta{}, text)
	return rep.Text, err
}

// ProvideTurn 拼上下文 → 流式调用 → 记历史；失败回退 backup 并如实标记。
func (s *StreamingTurn) ProvideTurn(meta turn.Meta, text string) (turn.Reply, error) {
	return s.provide(context.Background(), meta, text)
}

// ProvideTurnCtx 是 B7① 的取消真接线（流式路径）：调用方取消后 SSE 读立即结束，
// 并且**不**进回退——取消不是"主提供方失败"，把取消当失败会额外花一次 backup 调用
// 造出一条用户没要的回复。超时仍然回退（那是既有的降级口径）。
func (s *StreamingTurn) ProvideTurnCtx(ctx context.Context, meta turn.Meta, text string) (turn.Reply, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return turn.Reply{}, err
	}
	return s.provide(ctx, meta, text)
}

func (s *StreamingTurn) provide(parent context.Context, meta turn.Meta, text string) (turn.Reply, error) {
	ctx, cancel := context.WithTimeout(parent, s.timeout)
	defer cancel()

	s.mu.Lock()
	msgs := append([]Message(nil), s.history[meta.SessionID]...)
	s.mu.Unlock()
	msgs = append(msgs, Message{Role: "user", Content: text})

	rep, err := s.streamer.CompleteStream(ctx, msgs, s.sink)
	out := turn.Reply{
		Text: rep.Text, Model: rep.Model, PromptTokens: rep.PromptTokens,
		CompletionTokens: rep.CompletionTokens, DurationMS: rep.DurationMS,
		Fallback: rep.Fallback, FallbackReason: rep.Reason, Provider: s.ID(),
	}
	if err != nil {
		// 调用方取消：原样返回，不进回退（见 ProvideTurnCtx 注释）。
		if errors.Is(err, context.Canceled) {
			return turn.Reply{}, err
		}
		// 主提供方失败：回退到 backup 的 Complete（离线产出，不再依赖网络）。
		// 回退原因只有 timeout/upstream_error 两种，与既有 Fallback 同口径；
		// 回退产物标记 Fallback=true，调用方据此不按成功计量。
		reason := ReasonUpstreamError
		if errors.Is(err, errTimeout) {
			reason = ReasonTimeout
		}
		fbctx, fbcancel := context.WithTimeout(context.Background(), s.timeout)
		defer fbcancel()
		fb, fbErr := s.backup.Complete(fbctx, []Message{{Role: "user", Content: text}})
		if fbErr != nil {
			return turn.Reply{}, fbErr
		}
		out = turn.Reply{
			Text: fb.Text, Provider: s.ID(), Fallback: true, FallbackReason: reason,
			DurationMS: fb.DurationMS,
		}
	}

	s.mu.Lock()
	h := append(msgs, Message{Role: "assistant", Content: out.Text})
	if len(h) > historyLimit {
		h = h[len(h)-historyLimit:]
	}
	s.history[meta.SessionID] = h
	s.mu.Unlock()
	return out, nil
}

// OnDelta 让 StreamingTurn 自身可作为 sink（便于单测收集），默认空实现由装配方覆盖。
// 这里不实现——sink 是构造参数，避免"自己回调自己"的递归。
