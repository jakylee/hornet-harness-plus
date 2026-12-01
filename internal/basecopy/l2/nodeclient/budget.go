package nodeclient

// budget.go 是 Node 侧的单帧写预算（T1）。
//
// 为什么两侧都要：Hub 写不出去会卡住自己的回合与心跳协程，Node 写不出去会卡住自己的
// 回合循环——两侧都是"对方不读 → 内核缓冲满 → `Write` 永久阻塞"。只治一侧，另一侧
// 照样能把进程挂死（`hbmin` 是单连接单进程，挂住就是全挂）。

import (
	"net"
	"time"
)

// WriteBudget 是 Node 侧单帧写预算（10s，与 Hub 侧 `WriteBudgetDefault` 同口径）。
//
// 为什么不设更短：写帧是"交给内核"，正常在毫秒级；等 10s 还没写完只能是对方不读
// 或链路已断。设得更短会在慢速链路上误伤正常帧。
const WriteBudget = 10 * time.Second

// writeFrame 带预算写一帧：设截止 → 写 → 清截止。
//
// 清截止是必须的：`net.Conn` 的截止是**粘性**的，留着会让下一次写提前失败。
func writeFrame(conn net.Conn, raw []byte, budget time.Duration) error {
	if budget <= 0 {
		budget = WriteBudget
	}
	if err := conn.SetWriteDeadline(time.Now().Add(budget)); err != nil {
		return err
	}
	_, err := conn.Write(raw)
	_ = conn.SetWriteDeadline(time.Time{})
	return err
}
