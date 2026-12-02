package modelgw

// http.go 是至少一个**真实**提供方：OpenAI 兼容的 `chat/completions` 端点。
//
// 边界：基座不认厂商，只认这个形状；密钥只从配置读入内存，不进日志、不进审计、不进错误串
// （错误串只带状态码与分类）。端点地址来自配置，不在代码里写默认厂商域名。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// HTTPConfig 是真实提供方的配置。
type HTTPConfig struct {
	// BaseURL 是 API 根，例如 `https://host/api/paas/v4`；调用路径为 `<BaseURL>/chat/completions`。
	BaseURL string
	Model   string
	APIKey  string
	// Timeout 是单次调用预算；<=0 取 DefaultHTTPTimeout。
	Timeout time.Duration
}

// DefaultHTTPTimeout 是单次调用缺省预算。
const DefaultHTTPTimeout = 60 * time.Second

// HTTPProvider 是 OpenAI 兼容提供方。
type HTTPProvider struct {
	cfg    HTTPConfig
	client *http.Client
}

// NewHTTP 构造提供方。缺地址或模型即拒绝构造——不猜默认端点、不猜默认模型。
func NewHTTP(cfg HTTPConfig) (*HTTPProvider, error) {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, fmt.Errorf("modelgw: 缺 base_url")
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, fmt.Errorf("modelgw: 缺 model")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultHTTPTimeout
	}
	// 不用裸 `http.Client{Timeout: ...}`：Transport 为 nil 时会落到 http.DefaultTransport，
	// 它自带 30s 拨号上限与 10s TLS 握手上限，不受 timeout_ms 控制。那会让"单次调用预算"
	// 这个配置在三处各有一个真值，拨号失败也会以隐藏上限触发。
	//
	// Clone 而非改 DefaultTransport：后者是包级共享对象，改它会影响同进程里的其他 HTTP 客户端。
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, fmt.Errorf("modelgw: DefaultTransport 不是 *http.Transport")
	}
	transport := base.Clone()
	dialer := &net.Dialer{Timeout: cfg.Timeout, KeepAlive: 30 * time.Second}
	transport.DialContext = dialer.DialContext
	transport.TLSHandshakeTimeout = cfg.Timeout
	// 响应头读取不另设时钟：它已由 Client.Timeout 的总预算覆盖。再设一个
	// ResponseHeaderTimeout 会出现两个同时到点的时钟，错误形态随调度变化
	// （Linux 上先撞它，得到非 DeadlineExceeded 的超时串）。
	return &HTTPProvider{
		cfg:    cfg,
		client: &http.Client{Transport: transport, Timeout: cfg.Timeout},
	}, nil
}

// ID 返回提供方标识。`llm.` 前缀是 `cost/meter` 的归因口径（hubsvc 只对 `llm.` 前缀计量），
// 治理层自己写计量时也按同一前缀判定「这笔账已由谁写」。
func (p *HTTPProvider) ID() string { return "llm." + p.cfg.Model }

// Model 返回模型名。
func (p *HTTPProvider) Model() string { return p.cfg.Model }

// chatRequest 是 OpenAI 兼容请求体：只发模型与一条用户消息，不发温度等默认参数
// （默认值属部署口径，不在代码里替用户决定）。
type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

// Complete 发一次真实调用。
func (p *HTTPProvider) Complete(ctx context.Context, req Request) (Completion, error) {
	start := time.Now()
	body, err := json.Marshal(chatRequest{
		Model:    p.cfg.Model,
		Messages: []chatMessage{{Role: "user", Content: req.Prompt}},
	})
	if err != nil {
		return Completion{}, &Error{Class: NotDelivered, Reason: "encode_failed", Err: err}
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.cfg.BaseURL, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Completion{}, &Error{Class: NotDelivered, Reason: "request_build_failed", Err: err}
	}
	hreq.Header.Set("Content-Type", "application/json")
	if p.cfg.APIKey != "" {
		hreq.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	}
	// A-02 §2.4 的可验证证据是"请求是否写出"，不是错误串长什么样：拨号、TLS 握手、
	// 代理 CONNECT 都可能失败在请求写出之前，而它们的错误形态彼此不同。httptrace
	// 在请求体真正写出后回调；未回调即证明上游不可能因这次请求产生计费。
	requestWritten := &atomic.Bool{}
	trace := &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				requestWritten.Store(true)
			}
		},
	}
	hreq = hreq.WithContext(httptrace.WithClientTrace(ctx, trace))
	resp, err := p.client.Do(hreq)
	if err != nil {
		return Completion{}, classifyTransport(err, requestWritten.Load())
	}
	defer resp.Body.Close()
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if rerr != nil {
		return Completion{}, &Error{Class: Uncertain, Reason: "read_body_failed", Err: rerr}
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return Completion{}, &Error{Class: Rejected, Reason: "provider_rate_limited"}
	case resp.StatusCode >= 500:
		// 提供方明确回了失败：按「未受理、未计费」退款。不把 5xx 当 unknown，
		// 否则每次上游抖动都要人工裁决。
		return Completion{}, &Error{Class: Rejected, Reason: fmt.Sprintf("provider_%d", resp.StatusCode)}
	case resp.StatusCode >= 400:
		return Completion{}, &Error{Class: Rejected, Reason: fmt.Sprintf("provider_%d", resp.StatusCode)}
	}
	var out chatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		// 200 但正文不可解：请求已经送到上游，无法证明未计费 → unknown。
		return Completion{}, &Error{Class: Uncertain, Reason: "decode_failed", Err: err}
	}
	if len(out.Choices) == 0 {
		return Completion{}, &Error{Class: Uncertain, Reason: "empty_choices"}
	}
	usage := out.Usage
	if usage == nil || (usage.PromptTokens <= 0 && usage.CompletionTokens <= 0) {
		// 有回复但没有可信用量：不能写 cost/meter，也就不能声称结算成功。
		return Completion{}, &Error{Class: Uncertain, Reason: "provider_usage_missing"}
	}
	return Completion{
		Text:             out.Choices[0].Message.Content,
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		DurationMS:       time.Since(start).Milliseconds(),
	}, nil
}

// classifyTransport 区分「没送出去」与「送出去了但结果不明」。
//
// 主判据是 httptrace.WroteRequest 是否成功回调：请求写出之前失败（拨号、TLS 握手、
// 代理 CONNECT）不可能让上游计费，按 NotDelivered 退款并允许有界回退；写出之后的
// 超时、连接重置、读响应中断都可能已经在上游产生计费，一律按 unknown 处理。
// 保留拨号阶段的 errno 判定只是为了给出更具体的 reason，不改变分类。
//
// 用户取消仍优先按 provider_canceled 处理（既有口径，见 dc9d31a），不在这里改语义。
func classifyTransport(err error, requestWritten bool) *Error {
	if errors.Is(err, context.Canceled) {
		return &Error{Class: Uncertain, Reason: "provider_canceled", Err: err}
	}
	var op *net.OpError
	if errors.As(err, &op) {
		if op.Op == "dial" || errors.Is(op.Err, syscall.ECONNREFUSED) {
			return &Error{Class: NotDelivered, Reason: "provider_conn_refused", Err: err}
		}
	}
	if !requestWritten {
		return &Error{Class: NotDelivered, Reason: "provider_not_delivered", Err: err}
	}
	if isTimeout(err) {
		return &Error{Class: Uncertain, Reason: "provider_timeout", Err: err}
	}
	return &Error{Class: Uncertain, Reason: "provider_transport", Err: err}
}

// isTimeout 不只看 context.DeadlineExceeded：Go 1.22 的 Client.Timeout 在等待响应头时
// 给出的错误串与 1.27 不同，且不一定包装 DeadlineExceeded。net.Error.Timeout()
// 是跨版本稳定的判据。
func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
