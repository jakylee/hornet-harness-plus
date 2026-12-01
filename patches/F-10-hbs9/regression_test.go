package f10test

import (
	"strings"
	"testing"

	wire "github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

func TestF10_ProtoAndAppVersion(t *testing.T) {
	if wire.ProtoVersion != "hbs/9" {
		t.Fatalf("ProtoVersion = %q, want hbs/9", wire.ProtoVersion)
	}
	if wire.AppVersion != "0.1.0" {
		t.Fatalf("AppVersion = %q, want 0.1.0", wire.AppVersion)
	}
}

func TestF10_BuildHelloCarriesAppVersion(t *testing.T) {
	hello, err := wire.BuildHello(
		strings.Repeat("11", 32),
		"standard",
		"root-1",
		nil,
		make([]byte, 32),
		"nonce-c",
	)
	if err != nil {
		t.Fatalf("BuildHello: %v", err)
	}
	if got := hello["proto"]; got != "hbs/9" {
		t.Fatalf("hello.proto = %v, want hbs/9", got)
	}
	if got := hello["app_version"]; got != "0.1.0" {
		t.Fatalf("hello.app_version = %v, want 0.1.0", got)
	}
}

func TestF10_ErrorReasonOptional(t *testing.T) {
	plain := wire.ErrorBody("AUTH_FAILED")
	if _, ok := plain["reason"]; ok {
		t.Fatalf("ErrorBody 不应包含 reason: %+v", plain)
	}
	withReason := wire.ErrorBodyWithReason("AUTH_FAILED", "version")
	if withReason["code"] != "AUTH_FAILED" || withReason["reason"] != "version" {
		t.Fatalf("ErrorBodyWithReason = %+v", withReason)
	}
}

// ADR-01 §2.6 的版本口径：严格 X.Y.Z、按数值三元组比较、非法即不可比。
func TestF10_ParseVersionStrict(t *testing.T) {
	good := map[string][3]int{
		"0.1.0":    {0, 1, 0},
		"1.2.3":    {1, 2, 3},
		"10.20.30": {10, 20, 30},
	}
	for s, want := range good {
		v, ok := wire.ParseVersion(s)
		if !ok || v.Major != want[0] || v.Minor != want[1] || v.Patch != want[2] {
			t.Fatalf("ParseVersion(%q) = %+v ok=%v，期望 %v", s, v, ok, want)
		}
	}
	// 每一条都是 ADR 明确排除的形状：两段、四段、前导零、预发布、构建元数据、空段、非数字。
	bad := []string{"1.2", "1.2.3.4", "01.2.3", "1.02.3", "1.2.3-rc1", "1.2.3+build", "1..3", "a.b.c", "", " 1.2.3", "1.2.3 "}
	for _, s := range bad {
		if _, ok := wire.ParseVersion(s); ok {
			t.Fatalf("ParseVersion(%q) 应判非法", s)
		}
	}
}

func TestF10_VersionAtLeast(t *testing.T) {
	cases := []struct {
		got, min string
		atLeast  bool
		valid    bool
	}{
		{"0.1.0", "0.1.0", true, true},
		{"0.1.1", "0.1.0", true, true},
		{"0.2.0", "0.10.0", false, true},  // 数值比较，不是字符串比较
		{"0.10.0", "0.9.9", true, true},   // 同上：字符串比较会判错
		{"1.0.0", "0.9.9", true, true},
		{"0.0.9", "0.1.0", false, true},
		{"", "0.1.0", false, false},       // hello 缺 app_version
		{"0.1", "0.1.0", false, false},    // 形状不合法
		{"9.9.9", "", false, false},       // 门槛自身非法（装配期就该拒启）
	}
	for _, c := range cases {
		atLeast, valid := wire.VersionAtLeast(c.got, c.min)
		if atLeast != c.atLeast || valid != c.valid {
			t.Fatalf("VersionAtLeast(%q,%q) = (%v,%v)，期望 (%v,%v)", c.got, c.min, atLeast, valid, c.atLeast, c.valid)
		}
	}
}

func TestF10_HelloAppVersionReadsKey(t *testing.T) {
	if got := wire.HelloAppVersion(map[string]any{"app_version": "0.1.0"}); got != "0.1.0" {
		t.Fatalf("HelloAppVersion = %q", got)
	}
	// 缺键不臆造：返回空串，由 VersionAtLeast 判成"不合法"→ reason=version。
	if got := wire.HelloAppVersion(map[string]any{}); got != "" {
		t.Fatalf("缺键时应返回空串，实得 %q", got)
	}
	if wire.ReasonVersion != "version" {
		t.Fatalf("ReasonVersion = %q，闭集值是 version", wire.ReasonVersion)
	}
}
