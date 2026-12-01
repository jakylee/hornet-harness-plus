// Package providers 是 P14.2 的提供方适配层：把"一次模型调用"收成
// 统一接口 `Complete`，并为回合提供多轮上下文、超时与单向回退。
//
// 边界：
//   - 只做"进一次、出一次"的调用；回合编排、落链、计量写盘都在 `turn` / `hubsvc`。
//   - 凭据只从本地 `env` 文件读，日志与错误信息只报长度与状态码，不回显密钥。
//   - 回退是**单向**的：主提供方失败一次即回退到备份提供方，不反复重试、
//     不回退回主提供方；回退结果标记 `Fallback` 与 `Reason`，调用方据此不计成功。
package providers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/turn"
)

// 回退原因：只这两个，调用方与门禁按字符串比对。
const (
	ReasonTimeout       = "timeout"
	ReasonUpstreamError = "upstream_error"
)

// Message 是对话里的一条消息；`Role` 取 `system`/`user`/`assistant`。
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Reply 是一次调用的结果。`Usage` 为 0 表示上游没给计量，不伪造。
type Reply struct {
	Text             string
	Model            string
	PromptTokens     int
	CompletionTokens int
	DurationMS       int64
	Fallback         bool
	Reason           string
}

// Provider 是统一调用接口。
type Provider interface {
	// ID 是可审计标识，例如 `llm.glm-4-flash` 或 `echo`。
	ID() string
	Complete(ctx context.Context, msgs []Message) (Reply, error)
}

// OpenAIConfig 是 OpenAI 兼容 chat 端点的最小配置。
type OpenAIConfig struct {
	BaseURL string
	Model   string
	APIKey  string
	// Timeout 为 0 时用 defaultTimeout；门禁会注入更短的值。
	Timeout time.Duration
}

// defaultTimeout 与 `llmprecall` 单次调用口径一致，避免两处各定一个 60s。
const defaultTimeout = 60 * time.Second

// OpenAI 是 OpenAI 兼容端点的实现（智谱 v4 同构）。
type OpenAI struct {
	cfg  OpenAIConfig
	http *http.Client
}

// NewOpenAI 构造提供方；缺 BaseURL/Model/APIKey 即拒（不猜默认值）。
func NewOpenAI(cfg OpenAIConfig) (*OpenAI, error) {
	if cfg.BaseURL == "" || cfg.Model == "" || cfg.APIKey == "" {
		return nil, errors.New("providers: LLM 配置不全")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &OpenAI{cfg: cfg, http: &http.Client{Timeout: timeout}}, nil
}

// ID 返回 `llm.<model>`。
func (o *OpenAI) ID() string { return "llm." + o.cfg.Model }

// Redacted 描述配置但不出密钥（`key_len` 只给长度）。
func (o *OpenAI) Redacted() string {
	return fmt.Sprintf("provider=openai-compat model=%s key_len=%d base=%s", o.cfg.Model, len(o.cfg.APIKey), o.cfg.BaseURL)
}

// Complete 调一次 `chat/completions`。
func (o *OpenAI) Complete(ctx context.Context, msgs []Message) (Reply, error) {
	start := time.Now()
	body := map[string]any{
		"model":    o.cfg.Model,
		"messages": msgs,
	}
	b, err := json.Marshal(body)
	if err != nil {
		return Reply{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(o.cfg.BaseURL, "/")+"/chat/completions", bytes.NewReader(b))
	if err != nil {
		return Reply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+o.cfg.APIKey)
	resp, err := o.http.Do(req)
	if err != nil {
		// 超时是"没拿到"，不是"上游拒"：这里必须区分，调用方据此回退并落不同原因。
		if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
			return Reply{}, errTimeout
		}
		var nerr interface{ Timeout() bool }
		if errors.As(err, &nerr) && nerr.Timeout() {
			return Reply{}, errTimeout
		}
		return Reply{}, fmt.Errorf("providers: 请求失败：%w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Reply{}, err
	}
	if resp.StatusCode != http.StatusOK {
		// 不回响应体原文：上游报错常带请求回显。
		return Reply{}, fmt.Errorf("%w: status %d", errUpstream, resp.StatusCode)
	}
	var out struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return Reply{}, err
	}
	if len(out.Choices) == 0 || strings.TrimSpace(out.Choices[0].Message.Content) == "" {
		return Reply{}, fmt.Errorf("%w: 空回复", errUpstream)
	}
	model := out.Model
	if model == "" {
		model = o.cfg.Model
	}
	return Reply{
		Text:             out.Choices[0].Message.Content,
		Model:            model,
		PromptTokens:     out.Usage.PromptTokens,
		CompletionTokens: out.Usage.CompletionTokens,
		DurationMS:       time.Since(start).Milliseconds(),
	}, nil
}

var (
	errTimeout  = errors.New("providers: 调用超时")
	errUpstream = errors.New("providers: 上游失败")
)

// StreamSink 是流式增量接收口（D-147 阶段 C）：模型每产出一段 delta 调一次 OnDelta，
// 全部结束时返回累计结果。它与阶段 B 的 `streamfanout.Chunk` 对接——本层只负责
// 从 SSE 读增量，切帧/摘要/拼接仍由 streamfanout 负责，不重复切帧。
type StreamSink interface {
	OnDelta(delta string)
}

// Streamer 是可选接口：`OpenAI` 实现它，`Provider` 主接口不变（Complete 行为零回归）。
// 不支持流式的提供方（echo/Fallback）不实现，调用方按 Complete 回退。
type Streamer interface {
	CompleteStream(ctx context.Context, msgs []Message, sink StreamSink) (Reply, error)
}

// CompleteStream 走 SSE (`text/event-stream`) 逐增量读 `chat/completions`。
//
// 与 Complete 的差异只在读取方式：请求体多 `stream:true`，响应逐行解析 `data:`，
// 把 `choices[0].delta.content` 累加并通过 sink 回调；`[DONE]` 结束。usage 在末帧
// （若上游给了）一并返回，没给就是 0（不伪造）。错误分类与 Complete 完全一致：
// 超时→errTimeout（触发回退并落 timeout 原因），上游非 200/空回复→errUpstream。
func (o *OpenAI) CompleteStream(ctx context.Context, msgs []Message, sink StreamSink) (Reply, error) {
	start := time.Now()
	body := map[string]any{"model": o.cfg.Model, "messages": msgs, "stream": true}
	b, err := json.Marshal(body)
	if err != nil {
		return Reply{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(o.cfg.BaseURL, "/")+"/chat/completions", bytes.NewReader(b))
	if err != nil {
		return Reply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+o.cfg.APIKey)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := o.http.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
			return Reply{}, errTimeout
		}
		var nerr interface{ Timeout() bool }
		if errors.As(err, &nerr) && nerr.Timeout() {
			return Reply{}, errTimeout
		}
		return Reply{}, fmt.Errorf("providers: 请求失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Reply{}, fmt.Errorf("%w: status %d", errUpstream, resp.StatusCode)
	}

	var text strings.Builder
	var model string
	var promptTok, completionTok int
	sc := bufio.NewScanner(io.LimitReader(resp.Body, 1<<20))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue // 注释/空白/事件名行忽略
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var ev struct {
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return Reply{}, fmt.Errorf("%w: SSE 帧不可解：%v", errUpstream, err)
		}
		if ev.Model != "" {
			model = ev.Model
		}
		if ev.Usage != nil {
			promptTok, completionTok = ev.Usage.PromptTokens, ev.Usage.CompletionTokens
		}
		for _, ch := range ev.Choices {
			if ch.Delta.Content == "" {
				continue
			}
			text.WriteString(ch.Delta.Content)
			if sink != nil {
				sink.OnDelta(ch.Delta.Content)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return Reply{}, err
	}
	out := text.String()
	if strings.TrimSpace(out) == "" {
		return Reply{}, fmt.Errorf("%w: 空回复", errUpstream)
	}
	if model == "" {
		model = o.cfg.Model
	}
	return Reply{
		Text: out, Model: model, PromptTokens: promptTok, CompletionTokens: completionTok,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

// Fallback 是单向回退：主提供方失败（超时或上游错）即用备份产出一次回复。
// 主提供方成功时不碰备份，也不做第二次尝试。
type Fallback struct {
	Primary  Provider
	Backup   Provider
	Timeout  time.Duration
	backupID string
}

// NewFallback 构造回退链；备份必须是能离线产出的 `echo`，否则"回退"会再依赖网络。
func NewFallback(primary, backup Provider, timeout time.Duration) (*Fallback, error) {
	if primary == nil || backup == nil {
		return nil, errors.New("providers: 回退链缺提供方")
	}
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &Fallback{Primary: primary, Backup: backup, Timeout: timeout}, nil
}

// ID 返回 `llm.<model>|echo` 形态，便于审计看出有没有回退能力。
func (f *Fallback) ID() string { return f.Primary.ID() }

// Complete 主提供方失败一次即回退；回退结果带 `Fallback` 与 `Reason`。
func (f *Fallback) Complete(ctx context.Context, msgs []Message) (Reply, error) {
	cctx, cancel := context.WithTimeout(ctx, f.Timeout)
	defer cancel()
	rep, err := f.Primary.Complete(cctx, msgs)
	if err == nil {
		return rep, nil
	}
	reason := ReasonUpstreamError
	if errors.Is(err, errTimeout) || errors.Is(err, context.DeadlineExceeded) {
		reason = ReasonTimeout
	}
	rep, berr := f.Backup.Complete(ctx, msgs)
	if berr != nil {
		return Reply{}, fmt.Errorf("providers: 回退也失败：%v（主因 %s）", berr, reason)
	}
	rep.Fallback = true
	rep.Reason = reason
	return rep, nil
}

// Echo 是离线备份提供方：把最后一条 user 消息原样回显，带显式回退标记。
type Echo struct{}

// ID 返回 `echo`。
func (Echo) ID() string { return "echo" }

// Complete 回显最后一条 user 消息；没有 user 消息即报错，不产空回复。
func (Echo) Complete(_ context.Context, msgs []Message) (Reply, error) {
	start := time.Now()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" && strings.TrimSpace(msgs[i].Content) != "" {
			return Reply{Text: "[llm-fallback] " + msgs[i].Content, Model: "echo", DurationMS: time.Since(start).Milliseconds()}, nil
		}
	}
	return Reply{}, errors.New("providers: 回退无可用 user 文本")
}

// Turn 把 Provider 接到回合编排：维持每会话的最近若干轮上下文。
type Turn struct {
	p       Provider
	timeout time.Duration

	mu      sync.Mutex
	history map[string][]Message
}

// historyLimit 是每会话保留的消息条数上限（一问一答两条）。
// 只影响上下文长度，不影响事实链：正文本来就不进链。
const historyLimit = 20

// NewTurn 构造回合适配器；`p` 为 nil 即拒（不静默退回 echo）。
func NewTurn(p Provider, timeout time.Duration) (*Turn, error) {
	if p == nil {
		return nil, errors.New("providers: 回合提供方为空")
	}
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &Turn{p: p, timeout: timeout, history: map[string][]Message{}}, nil
}

// ID 透传提供方标识。
func (t *Turn) ID() string { return t.p.ID() }

// Provide 让适配器同时满足旧接口：无归属时按"无会话"调用，行为与 ProvideTurn 一致。
// 存在是为兼容只认 `turn.Provider` 的装配路径；Hub 走 ProvideTurn。
func (t *Turn) Provide(text string) (string, error) {
	rep, err := t.ProvideTurn(turn.Meta{}, text)
	return rep.Text, err
}

// ProvideTurn 拼上下文、调一次、把一问一答记进该会话历史。
// 回退时同样记历史，但标记由调用方读取，避免"失败被当成成功"。
func (t *Turn) ProvideTurn(meta turn.Meta, text string) (turn.Reply, error) {
	return t.provide(context.Background(), meta, text)
}

// ProvideTurnCtx 是 B7① 的取消真接线：调用方的 ctx 与提供方自己的超时**串联**
// （`WithTimeout(ctx, …)` 取两者中先到者），取消即断底层 HTTP 请求。
//
// 取消原样返回 `context.Canceled`，不做"取消 → echo 回退"：回退会把用户已喊停的
// 回合变成一条假回复，比不回复更坏（`turn.CtxContextual` 的接口义务）。
func (t *Turn) ProvideTurnCtx(ctx context.Context, meta turn.Meta, text string) (turn.Reply, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return turn.Reply{}, err
	}
	return t.provide(ctx, meta, text)
}

func (t *Turn) provide(parent context.Context, meta turn.Meta, text string) (turn.Reply, error) {
	if strings.TrimSpace(text) == "" {
		return turn.Reply{}, turn.ErrEmptyText
	}
	sid := meta.SessionID
	if sid == "" {
		sid = "no-session"
	}
	t.mu.Lock()
	msgs := append([]Message(nil), t.history[sid]...)
	t.mu.Unlock()
	msgs = append(msgs, Message{Role: "user", Content: text})

	start := time.Now()
	ctx, cancel := context.WithTimeout(parent, t.timeout)
	defer cancel()
	rep, err := t.p.Complete(ctx, msgs)
	if err != nil {
		return turn.Reply{}, err
	}
	if rep.DurationMS == 0 {
		rep.DurationMS = time.Since(start).Milliseconds()
	}

	t.mu.Lock()
	h := append(append([]Message(nil), t.history[sid]...), Message{Role: "user", Content: text}, Message{Role: "assistant", Content: rep.Text})
	if len(h) > historyLimit {
		h = h[len(h)-historyLimit:]
	}
	t.history[sid] = h
	t.mu.Unlock()

	return turn.Reply{
		Text:             rep.Text,
		Provider:         t.p.ID(),
		Model:            rep.Model,
		PromptTokens:     rep.PromptTokens,
		CompletionTokens: rep.CompletionTokens,
		DurationMS:       rep.DurationMS,
		Fallback:         rep.Fallback,
		FallbackReason:   rep.Reason,
	}, nil
}

// ResetSession 清掉某会话上下文（会话断开即清，避免跨会话串话）。
func (t *Turn) ResetSession(sid string) {
	t.mu.Lock()
	delete(t.history, sid)
	t.mu.Unlock()
}
