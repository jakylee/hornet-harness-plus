// Package llmprecall 是 P7.4「七面真实接线」的 **`llm/pre-call`** 一段：
// 真实调用一次模型之前，先经 `approvalgate.LLMPreCall` 核验 `approval_ref`；
// 核验不过就不发请求（连"先试一下再拒"都不做）。
//
// 凭据只从本地 `env` 文件读（`HORNETAGENT_LLM_*`），**不进仓库、不进日志、不进事件**：
// 任何输出都只带长度与首个非敏感标识，密钥字符不落到 stdout、错误信息或审计事件里。
package llmprecall

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvaldim"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvalgate"
)

// 配置里的 provider 只用来选端点：基座不认厂商，只认一个 OpenAI 兼容的 chat 端点。
const (
	ProviderZhipu  = "zhipu"
	zhipuBaseURL   = "https://open.bigmodel.cn/api/paas/v4"
	defaultTimeout = 60 * time.Second
)

// Config 是 `llm/pre-call` 的本地配置（来自 `env`）。
type Config struct {
	Provider string
	BaseURL  string
	Model    string
	APIKey   string
}

// ConfigFromEnvFile 从 `KEY=VALUE` 形态的本地 env 文件读取 LLM 配置。
// 只认三个键；缺任一即 `CONFIG_INVALID`（缺键不猜默认模型）。
func ConfigFromEnvFile(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, &approvaldim.Error{Code: "CONFIG_INVALID", Detail: "ENV_FILE_UNREADABLE", Msg: err.Error()}
	}
	get := func(key string) string {
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "#") || !strings.HasPrefix(line, key+"=") {
				continue
			}
			return strings.Trim(strings.TrimSpace(line[len(key)+1:]), "\"'")
		}
		return ""
	}
	cfg := Config{
		Provider: strings.ToLower(get("HORNETAGENT_LLM_PROVIDER")),
		Model:    get("HORNETAGENT_LLM_MODEL"),
		APIKey:   get("HORNETAGENT_LLM_API_KEY"),
	}
	if cfg.Provider == "" || cfg.Model == "" || cfg.APIKey == "" {
		return Config{}, &approvaldim.Error{Code: "CONFIG_INVALID", Detail: "LLM_CONFIG_INCOMPLETE"}
	}
	switch cfg.Provider {
	case ProviderZhipu:
		cfg.BaseURL = zhipuBaseURL
	default:
		return Config{}, &approvaldim.Error{Code: "CONFIG_INVALID", Detail: "LLM_PROVIDER_UNSUPPORTED", Msg: cfg.Provider}
	}
	return cfg, nil
}

// Client 是 `llm/pre-call` 的真实调用点。
type Client struct {
	cfg  Config
	gate *approvalgate.Gate
	http *http.Client
}

// New 构造客户端。没有核验器即拒绝构造：不经审批就调模型等于绕过审批。
func New(cfg Config, gate *approvalgate.Gate) (*Client, error) {
	if gate == nil {
		return nil, &approvaldim.Error{Code: "CONFIG_INVALID", Detail: "APPROVAL_GATE_MISSING"}
	}
	if cfg.APIKey == "" || cfg.Model == "" || cfg.BaseURL == "" {
		return nil, &approvaldim.Error{Code: "CONFIG_INVALID", Detail: "LLM_CONFIG_INCOMPLETE"}
	}
	return &Client{cfg: cfg, gate: gate, http: &http.Client{Timeout: defaultTimeout}}, nil
}

// Ask 生成一次待批准的 `llm/pre-call` 请求（幂等键必填，§10.4）。
func Ask(port approver, requestID, userID, approverHint, paramsDigest string, now time.Time, deadline time.Time) (approvaldim.Verdict, error) {
	req := approvaldim.Request{
		RequestID: requestID, TurnID: "turn-llm", UserID: userID, ApproverHint: approverHint,
		Method: "llm.chat", ParamsDigest: paramsDigest, SideEffect: "state_change",
		Mount: approvaldim.MountLLMPreCall, IdempotencyKey: "idem-" + requestID,
		CreatedAt: now, Deadline: deadline, Reason: "llm_call",
	}
	return port.Ask(req, now)
}

// approver 是 `approvalport.Port` 的最小接口，便于测试注入。
type approver interface {
	Ask(approvaldim.Request, time.Time) (approvaldim.Verdict, error)
}

// PreCall 核验 `approval_ref` 后真实调用模型；核验不过直接返回裁决，不触网。
// 返回的 `text` 是模型回复；`Digest` 只回参数摘要，不回密钥。
func (c *Client) PreCall(ref, paramsDigest, prompt string, now time.Time) (string, approvaldim.Verdict) {
	v := c.gate.LLMPreCall(ref, approvalgate.Action{
		Method: "llm.chat", ParamsDigest: paramsDigest, Cap: "llm.chat", SideEffect: "state_change"}, now)
	if !v.Allowed {
		return "", v
	}
	text, err := c.chat(prompt)
	if err != nil {
		// 网络/上游失败不伪造回复：按可外发码回报，调用点据此决定回退。
		return "", approvaldim.Verdict{Code: "TOOL_TIMEOUT", Detail: "LLM_CALL_FAILED", ApprovalRef: ref}
	}
	return text, approvaldim.Verdict{Allowed: true, Code: approvaldim.CodeOK, ApprovalRef: ref}
}

func (c *Client) chat(prompt string) (string, error) {
	body := map[string]any{
		"model":    c.cfg.Model,
		"messages": []map[string]string{{"role": "user", "content": prompt}},
	}
	b, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequest(http.MethodPost, c.cfg.BaseURL+"/chat/completions", bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		// 不回响应体原文：上游报错里可能带请求回显，只报状态码。
		return "", errors.New("llm status " + fmt.Sprint(resp.StatusCode))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if len(out.Choices) == 0 {
		return "", errors.New("empty choices")
	}
	return out.Choices[0].Message.Content, nil
}

// Redacted 描述配置但不出密钥（供日志/文档核对）。
func (c *Client) Redacted() string {
	return fmt.Sprintf("provider=%s model=%s key_len=%d base=%s", c.cfg.Provider, c.cfg.Model,
		len(c.cfg.APIKey), c.cfg.BaseURL)
}
