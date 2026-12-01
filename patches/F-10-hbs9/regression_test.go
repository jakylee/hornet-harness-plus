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
