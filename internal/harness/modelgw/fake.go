package modelgw

// fake.go 是可脚本化的假提供方：故障注入的开关全在这一个实现里，生产路径永远不装它。
//
// 为什么假提供方也实现 `Provider` 而不是在治理层打桩：G-04/G-05 要判的是
// 「拒绝时提供方计数为 0」「超时进 unknown 且不重试」「回退重新审批」——这些性质只有在
// 调用真的穿过治理层时才成立，桩在治理层上就等于把被测对象换掉了。

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// 假提供方的脚本动作。
const (
	StepOK          = "ok"
	StepRateLimited = "rate_limited"
	StepServerError = "server_error"
	StepTimeout     = "timeout"
	StepStreamCut   = "stream_cut"
	StepConnRefused = "conn_refused"
	StepBadUsage    = "bad_usage"
	StepSlow        = "slow"
)

// FakeStep 是一次调用的脚本：`Kind` 为空按 `ok` 处理。
type FakeStep struct {
	Kind             string
	Text             string
	PromptTokens     int
	CompletionTokens int
	// Delay 只对 `slow` 生效；语义是「调用会占用这么久」，用于制造槽位争用。
	Delay time.Duration
}

// FakeProvider 按脚本逐次返回，用尽后重复最后一步。
type FakeProvider struct {
	id, model string
	mu        sync.Mutex
	steps     []FakeStep
	calls     int
}

// NewFake 构造假提供方；`steps` 为空时退化为「永远成功、回显正文」。
func NewFake(id, model string, steps ...FakeStep) *FakeProvider {
	if id == "" {
		id = "llm.fake"
	}
	if model == "" {
		model = "fake-1"
	}
	if len(steps) == 0 {
		steps = []FakeStep{{Kind: StepOK, PromptTokens: 3, CompletionTokens: 5}}
	}
	return &FakeProvider{id: id, model: model, steps: steps}
}

// ID 返回提供方标识。
func (f *FakeProvider) ID() string { return f.id }

// Model 返回模型名。
func (f *FakeProvider) Model() string { return f.model }

// Calls 返回已发生的调用次数。准入拒绝用例必须断言它没变。
func (f *FakeProvider) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// Complete 按脚本返回一次调用结果。
func (f *FakeProvider) Complete(ctx context.Context, req Request) (Completion, error) {
	f.mu.Lock()
	idx := f.calls
	f.calls++
	f.mu.Unlock()
	step := f.steps[len(f.steps)-1]
	if idx < len(f.steps) {
		step = f.steps[idx]
	}
	switch step.Kind {
	case "", StepOK:
		text := step.Text
		if text == "" {
			text = "fake:" + req.Prompt
		}
		return Completion{Text: text, PromptTokens: step.PromptTokens, CompletionTokens: step.CompletionTokens}, nil
	case StepSlow:
		select {
		case <-time.After(step.Delay):
		case <-ctx.Done():
			return Completion{}, &Error{Class: Uncertain, Reason: "provider_canceled", Err: ctx.Err()}
		}
		text := step.Text
		if text == "" {
			text = "slow:" + req.Prompt
		}
		return Completion{Text: text, PromptTokens: step.PromptTokens, CompletionTokens: step.CompletionTokens}, nil
	case StepRateLimited:
		return Completion{}, &Error{Class: Rejected, Reason: "provider_rate_limited"}
	case StepServerError:
		return Completion{}, &Error{Class: Rejected, Reason: "provider_5xx"}
	case StepTimeout:
		return Completion{}, &Error{Class: Uncertain, Reason: "provider_timeout"}
	case StepStreamCut:
		return Completion{}, &Error{Class: Uncertain, Reason: "provider_stream_cut"}
	case StepBadUsage:
		// 有回复、但没有可信用量：不能结算，只能进 unknown（A-02 §2.5）。
		return Completion{}, &Error{Class: Uncertain, Reason: "provider_usage_missing"}
	case StepConnRefused:
		return Completion{}, &Error{Class: NotDelivered, Reason: "provider_conn_refused"}
	default:
		return Completion{}, &Error{Class: Uncertain, Reason: fmt.Sprintf("provider_unknown_step:%s", step.Kind)}
	}
}
