package audit

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// ErrBadHead 表示续链指针不是一条合法链头摘要。
var ErrBadHead = errors.New("audit: 链头摘要非法")

// Resume 从既有链头继续追加，用于**重启后接上同一条审计链**。
//
// 为什么需要它：`New` 恒以 `ZeroHash` 起链，重启再 `New` 会在同一个日志文件里
// 出现两个"首条"，`Verify` 到第二段必然报 prev_hash 不符。调用方必须先
// `factsink.ReadAudit` + `Verify` 证明盘上的链完整，再把返回的链头与条数交给本函数；
// 本包不读盘、不猜断点（"从最后一条接着写"与"链已断、重新起链"必须由调用方区分）。
func Resume(sink Sink, profile, head string, seq uint64) (*Chain, error) {
	if sink == nil {
		return nil, errors.New("audit: sink 不得为空（I6 不允许无落盘端的审计链）")
	}
	d, err := checkpointDensity(profile)
	if err != nil {
		return nil, err
	}
	if err := checkHead(head); err != nil {
		return nil, err
	}
	return &Chain{sink: sink, profile: profile, density: d, prev: head, seq: seq}, nil
}

func checkHead(head string) error {
	const prefix = "sha256:"
	if !strings.HasPrefix(head, prefix) {
		return fmt.Errorf("%w: 缺 %q 前缀", ErrBadHead, prefix)
	}
	body := strings.TrimPrefix(head, prefix)
	if len(body) != 64 {
		return fmt.Errorf("%w: 摘要长度 %d，应 64", ErrBadHead, len(body))
	}
	if _, err := hex.DecodeString(body); err != nil {
		return fmt.Errorf("%w: %v", ErrBadHead, err)
	}
	if body != strings.ToLower(body) {
		return fmt.Errorf("%w: 摘要必须小写", ErrBadHead)
	}
	return nil
}
