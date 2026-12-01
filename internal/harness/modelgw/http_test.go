package modelgw

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestHTTPProviderSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("路径不符: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("鉴权头不符: %q", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":5,"completion_tokens":7}}`))
	}))
	defer srv.Close()
	p, err := NewHTTP(HTTPConfig{BaseURL: srv.URL, Model: "m1", APIKey: "k"})
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	if p.ID() != "llm.m1" {
		t.Fatalf("提供方标识必须带 llm. 前缀，实得 %s", p.ID())
	}
	c, err := p.Complete(context.Background(), Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	if c.Text != "ok" || c.PromptTokens != 5 || c.CompletionTokens != 7 {
		t.Fatalf("回执不符: %+v", c)
	}
}

func TestHTTPProviderErrorClasses(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		class  FailureClass
		reason string
	}{
		{"限流", http.StatusTooManyRequests, `{}`, Rejected, "provider_rate_limited"},
		{"上游 5xx", http.StatusInternalServerError, `{}`, Rejected, "provider_500"},
		{"请求错", http.StatusBadRequest, `{}`, Rejected, "provider_400"},
		{"用量缺失", http.StatusOK, `{"choices":[{"message":{"content":"x"}}]}`, Uncertain, "provider_usage_missing"},
		{"空选择", http.StatusOK, `{"choices":[]}`, Uncertain, "empty_choices"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			p, err := NewHTTP(HTTPConfig{BaseURL: srv.URL, Model: "m1"})
			if err != nil {
				t.Fatalf("构造失败: %v", err)
			}
			_, err = p.Complete(context.Background(), Request{Prompt: "hi"})
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("应返回带分类的错误，实得 %v", err)
			}
			if e.Class != c.class || e.Reason != c.reason {
				t.Fatalf("分类/原因不符：得到 %d/%s，期望 %d/%s", e.Class, e.Reason, c.class, c.reason)
			}
		})
	}
}

func TestHTTPProviderConnectRefusedIsNotDelivered(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("占端口失败: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	p, err := NewHTTP(HTTPConfig{BaseURL: "http://" + addr, Model: "m1"})
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	_, err = p.Complete(context.Background(), Request{Prompt: "hi"})
	var e *Error
	if !errors.As(err, &e) || e.Class != NotDelivered {
		t.Fatalf("连接被拒应判未送达，实得 %v", err)
	}
}

func TestHTTPProviderContextTimeoutIsUncertain(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	p, err := NewHTTP(HTTPConfig{BaseURL: srv.URL, Model: "m1"})
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = p.Complete(ctx, Request{Prompt: "hi"})
	var e *Error
	if !errors.As(err, &e) || e.Class != Uncertain {
		t.Fatalf("取消/超时应判 unknown，实得 %v", err)
	}
}

func TestNewHTTPRequiresBaseURLAndModel(t *testing.T) {
	if _, err := NewHTTP(HTTPConfig{Model: "m"}); err == nil {
		t.Fatal("缺 base_url 必须拒绝构造")
	}
	if _, err := NewHTTP(HTTPConfig{BaseURL: "http://x"}); err == nil {
		t.Fatal("缺 model 必须拒绝构造")
	}
}

// 拨号超时虽然也带 context.DeadlineExceeded，但请求未送达，必须按 NotDelivered 处理。
func TestClassifyDialTimeoutIsNotDelivered(t *testing.T) {
	err := &url.Error{Op: "Post", URL: "https://example.invalid", Err: &net.OpError{
		Op: "dial", Net: "tcp", Err: context.DeadlineExceeded,
	}}
	got := classifyTransport(err)
	if got.Class != NotDelivered {
		t.Fatalf("拨号超时应判 NotDelivered，实得 class=%v reason=%s", got.Class, got.Reason)
	}
}

// 用户取消发生在拨号阶段时仍按取消处理，不伪装成未送达。
func TestClassifyCancelDuringDialIsCanceled(t *testing.T) {
	err := &url.Error{Op: "Post", URL: "https://example.invalid", Err: &net.OpError{
		Op: "dial", Net: "tcp", Err: context.Canceled,
	}}
	got := classifyTransport(err)
	if got.Class != Uncertain || got.Reason != "provider_canceled" {
		t.Fatalf("拨号阶段取消应判 provider_canceled，实得 class=%v reason=%s", got.Class, got.Reason)
	}
}

// 非拨号阶段的 deadline 仍是 unknown：请求可能已到上游。
func TestClassifyNonDialDeadlineIsUncertain(t *testing.T) {
	err := &url.Error{Op: "Post", URL: "https://example.invalid", Err: context.DeadlineExceeded}
	got := classifyTransport(err)
	if got.Class != Uncertain || got.Reason != "provider_timeout" {
		t.Fatalf("非拨号超时应判 provider_timeout，实得 class=%v reason=%s", got.Class, got.Reason)
	}
}
