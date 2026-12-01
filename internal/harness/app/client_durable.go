package app

// client_durable.go 是 F-04 的接线：Client 以**持久队列**为待发源常驻运行。
//
// 与 `RunClient`（一问一答、跑完退出）的区别只有三点，但这三点就是阶段 2 的交付：
//   1. 一次进程生命周期只调一次 `nodeclient.Run`（`clientrt.RunNode` 是唯一入口）；
//   2. 待发正文落盘，断线/强杀后重开队列即可续跑，`intent_id` 跨重启稳定；
//   3. 收工由 `stop`（信号）决定，退出前把队列现状交回调用方对账。

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/admin"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/nodeclient"
	"github.com/jakylee/hornet-harness-plus/internal/harness/clientrt"
	"github.com/jakylee/hornet-harness-plus/internal/harness/config"
)

// RunClientDurable 以 Client 形态常驻：队列驱动、断线重连、按信号收工。
//
// `text` 非空时先入队再开跑（顺序即语义：入队落盘成功才可能被发出，不会出现
// 「发出去了但盘上没有」）。`stop` 关闭后函数返回，最终快照写进 `out` 供运维对账。
func RunClientDurable(stop <-chan struct{}, cfg config.Config, q *clientrt.Queue, text string, out io.Writer) error {
	if cfg.Client == nil {
		return errors.New("缺少 client 配置")
	}
	if q == nil {
		return errors.New("缺少 outbox 队列")
	}
	c := cfg.Client
	if c.BundlePath == "" {
		return errors.New("client 缺 bundle_path：设备身份只能由 Server 端签发，不在本地生成")
	}
	bundle, err := admin.LoadBundle(c.BundlePath)
	if err != nil {
		return fmt.Errorf("载入设备 bundle 失败: %w", err)
	}
	if text != "" {
		it, err := q.Append(text)
		if err != nil {
			return fmt.Errorf("入队失败: %w", err)
		}
		fmt.Fprintf(out, "intent/queued intent=%s seq=%d\n", it.IntentID, it.Seq)
	}
	res, err := clientrt.RunNode(stop, clientrt.RunOptions{
		Queue: q,
		Client: nodeclient.Options{
			Addr:     c.HubAddr,
			Bundle:   bundle,
			Profile:  "standard",
			Timeout:  30 * time.Second,
			// TLS 只加密：身份仍由 bundle 的 hub_pub/hub_fp 固定，故不在此处做证书链校验。
			TLS:       c.TLS,
			TLSRootCA: c.TLSRootCA,
		},
	})
	if err != nil {
		return fmt.Errorf("常驻回合失败: %w", err)
	}
	fmt.Fprintf(out, "client/stopped run_id=%s turns=%d reconnects=%d ack_failures=%d pending=%d\n",
		q.RunID(), len(res.Turns), res.Reconnects, res.AckFailures, q.Len())
	return nil
}
