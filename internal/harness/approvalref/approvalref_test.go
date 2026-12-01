package approvalref

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/budgetpre"
)

func testKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成密钥失败: %v", err)
	}
	return priv
}

func baseReq() Request {
	return Request{
		IntentID: "i-1", TurnID: "t-i-1", CallIndex: 0,
		Provider: "llm.m1", Model: "m1",
		ParamsDigest: ParamsDigest("m1", "hello"), UserID: "u1", Quota: 10,
	}
}

func TestRequestIDIsStableAndSensitive(t *testing.T) {
	r := baseReq()
	a := RequestID(r)
	if a != RequestID(r) {
		t.Fatal("同输入必须得到同请求号")
	}
	r2 := r
	r2.CallIndex = 1
	if a == RequestID(r2) {
		t.Fatal("换调用序号必须换请求号")
	}
	r3 := r
	r3.ParamsDigest = ParamsDigest("m1", "other")
	if a == RequestID(r3) {
		t.Fatal("换参数摘要必须换请求号")
	}
	if len(a) != 32 {
		t.Fatalf("请求号应为 16 字节十六进制（32 字符），实得 %d", len(a))
	}
}

func TestAuthorizeSignAndBind(t *testing.T) {
	key := testKey(t)
	p, err := New(key, time.Minute, budgetpre.Limits{}, nil)
	if err != nil {
		t.Fatalf("构造审批端口失败: %v", err)
	}
	req := baseReq()
	rec, ref, err := p.Authorize(req)
	if err != nil {
		t.Fatalf("签发失败: %v", err)
	}
	got, err := Verify(p.Public(), ref, nil)
	if err != nil {
		t.Fatalf("验签失败: %v", err)
	}
	if got.RequestID != rec.RequestID || got.Provider != req.Provider {
		t.Fatalf("回执内容不符: %+v", got)
	}
	if err := Bind(got, req); err != nil {
		t.Fatalf("绑定应通过: %v", err)
	}
	// 幂等：同请求重复签发得到同一串。
	_, ref2, err := p.Authorize(req)
	if err != nil || ref2 != ref {
		t.Fatalf("重复签发应幂等：%v %v", err, ref2 == ref)
	}
}

func TestBindRejectsParameterDrift(t *testing.T) {
	p, err := New(testKey(t), time.Minute, budgetpre.Limits{}, nil)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	req := baseReq()
	rec, _, err := p.Authorize(req)
	if err != nil {
		t.Fatalf("签发失败: %v", err)
	}
	cases := map[string]Request{}
	c := req
	c.Provider = "llm.m2"
	cases["provider"] = c
	c = req
	c.Model = "m2"
	c.ParamsDigest = ParamsDigest("m2", "hello")
	cases["model"] = c
	c = req
	c.ParamsDigest = ParamsDigest("m1", "changed")
	cases["params"] = c
	c = req
	c.CallIndex = 7
	cases["call_index"] = c
	for name, want := range cases {
		if err := Bind(rec, want); err == nil {
			t.Fatalf("%s 漂移应绑定失败", name)
		}
	}
}

func TestForgedAndTamperedRefsRejected(t *testing.T) {
	p, err := New(testKey(t), time.Minute, budgetpre.Limits{}, nil)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	_, ref, err := p.Authorize(baseReq())
	if err != nil {
		t.Fatalf("签发失败: %v", err)
	}
	if _, err := Verify(nil, ref, nil); err == nil {
		t.Fatal("无公钥时不得通过")
	}
	if _, err := Verify(p.Public(), "apr1.forged.forged", nil); err == nil {
		t.Fatal("伪造串不得通过")
	}
	// 换一个公钥（另一个 Hub）必须验不过：客户端不会拿到第二套信任根。
	other := testKey(t).Public().(ed25519.PublicKey)
	if _, err := Verify(other, ref, nil); err == nil {
		t.Fatal("他人签发的回执不得通过")
	}
	// 截断签名必须验不过。
	if _, err := Verify(p.Public(), ref[:len(ref)-4], nil); err == nil {
		t.Fatal("截断回执不得通过")
	}
}

func TestExpiredReceiptRejected(t *testing.T) {
	now := time.Unix(1700000000, 0)
	p, err := New(testKey(t), time.Second, budgetpre.Limits{}, func() time.Time { return now })
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	_, ref, err := p.Authorize(baseReq())
	if err != nil {
		t.Fatalf("签发失败: %v", err)
	}
	later := func() time.Time { return now.Add(2 * time.Second) }
	if _, err := Verify(p.Public(), ref, later); err == nil {
		t.Fatal("过期回执不得通过")
	}
}

func TestBudgetHardStopBlocksBeforeProvider(t *testing.T) {
	hard := 5.0
	limits := budgetpre.Limits{Hard: &hard}
	p, err := New(testKey(t), time.Minute, limits, nil)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	if err := p.PreTurn("u1"); err != nil {
		t.Fatalf("首次前置校验应通过: %v", err)
	}
	req := baseReq()
	req.Quota = 6
	if _, _, err := p.Authorize(req); !errors.Is(err, ErrBudgetHardStop) {
		t.Fatalf("超硬限应拒，实得 %v", err)
	}
	if p.Stats().Blocked == 0 {
		t.Fatal("拒绝未计数")
	}
}

func TestSettleReleasesReservationAndRecordsSpend(t *testing.T) {
	hard := 100.0
	p, err := New(testKey(t), time.Minute, budgetpre.Limits{Hard: &hard}, nil)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	req := baseReq()
	req.Quota = 90
	rec, _, err := p.Authorize(req)
	if err != nil {
		t.Fatalf("签发失败: %v", err)
	}
	// 预占中的额度也算已用：再要 20 就超硬限。
	next := req
	next.CallIndex = 1
	next.Quota = 20
	if _, _, err := p.Authorize(next); !errors.Is(err, ErrBudgetHardStop) {
		t.Fatalf("预占额度应计入已用，实得 %v", err)
	}
	p.Settle(rec.RequestID, 3)
	after := req
	after.CallIndex = 2
	after.Quota = 90
	if _, _, err := p.Authorize(after); err != nil {
		t.Fatalf("结算后预占应已释放: %v", err)
	}
}
