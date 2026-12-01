package nodeclient

// errs.go 是重连判定的错误分类哨兵（T3）。
//
// 为什么要把字符串匹配换成哨兵：`retryable` 原来靠 `strings.Contains` 命中"派发执行失败"
// 就判**可重试**——于是"端侧拒执行/派发被判不可用"这类**业务性失败**被当成链路故障，
// 触发断连 → 500ms 重连 → 从续跑点重发同 `turn_id`，Hub 侧幂等命中不重复落链，但**模型
// 调用会再跑一遍**（重复计费）。分类必须由错误本身携带，不能由文案决定：文案会改。
//
// 三个哨兵对应三类失败，重连策略各不相同：
//   - `ErrStreamBroken`：传输层断了（读帧失败、心跳超时、写失败）——**可重试**；
//   - `ErrDispatchRejected`：派发被拒或端侧执行失败——**不可重试**（重试只会重复计费）；
//   - `ErrProtocol`：帧/契约/摘要不符——**不可重试**（重连不会让不合规的帧变合规）。

import "errors"

var (
	// ErrStreamBroken 表示这条连接的读或写已经断裂，重连是唯一出路。
	ErrStreamBroken = errors.New("nodeclient: 连接已断裂")
	// ErrOutboxRejected 是待发队列拒绝（满）：调用方应提示用户稍后再提交（§13.2）。
	ErrOutboxRejected = errors.New("nodeclient: 待发队列拒绝该 intent")
	// ErrDispatchRejected 表示派发未被接受或端侧执行失败（业务性拒绝，不是链路故障）。
	ErrDispatchRejected = errors.New("nodeclient: 派发被拒")
	// ErrProtocol 表示帧或契约不合规（对端与本端对协议的理解不一致）。
	ErrProtocol = errors.New("nodeclient: 协议不符")
	// ErrSourceStopped 是常驻循环的**正常**收口（F-04）：`Options.Stop` 关闭时返回它。
	//
	// 它是正常返回而不是失败：调用方据 `errors.Is` 判"按信号停下"，退出码为 0；
	// 若把它混进可重试集合，一次 Ctrl-C 会变成"断线了，重连"。
	ErrSourceStopped = errors.New("nodeclient: 待发源已停止")
)
