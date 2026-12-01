package nodeclient

// source.go —— F-04（§6.7）的结构分叉：待发 intent 由**持久队列**供给。
//
// 上游把待发正文放在 `Options.Turns []string` 里，一趟连接发完就结束，进程重启后
// `runID` 换代、`intent_id` 全变，队列里没发出去的那几条就再也对不上账。这里把
// 「谁供给待发」抽象成一个接口：
//
//   - `Next` 取一条待发（含 intent_id 与正文）：`intent_id` 由队列按 `(run_id, seq)`
//     派生，跨进程稳定，重发会被 Hub 侧 24h 幂等账本吞掉；
//   - `Acked` 在拿到结论后出队：返回错误即"删不掉"，条目**保留**并计入
//     `Result.AckFailures`——宁可重发，也不让一条已完成的回合在盘上凭空消失。
//
// 没有接源（`Options.Source == nil`）时，回合循环退回上游的 `texts` 切片路径，
// 门禁与既有单测的字节行为不变。

// Source 是待发 intent 的持久来源。
type Source interface {
	// Next 取一条待发；没有待发时返回 ok=false（非阻塞：连接要在等新条目的同时回心跳）。
	Next() (Item, bool)
	// Acked 报告某条 intent 已收口，实现方应把它从持久队列删掉。
	// 删除失败必须返回错误——调用方据此保留重发并记账。
	Acked(intentID string) error
}

// Item 是一条待发的 intent：号码与正文成对，缺一不可。
type Item struct {
	IntentID string
	Text     string
}
