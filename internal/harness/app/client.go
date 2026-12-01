package app

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/admin"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/nodeclient"
	"github.com/jakylee/hornet-harness-plus/internal/harness/config"
)

// RunClient 以 Client 形态出站：握手 → 一问一答 → 退出。
//
// 只做一次 nodeclient.Run，不在这里做重连、排空与队列——那些属阶段 2（F-04）。
func RunClient(cfg config.Config, text string, out io.Writer) error {
	if cfg.Client == nil {
		return errors.New("缺少 client 配置")
	}
	c := cfg.Client
	if c.BundlePath == "" {
		return errors.New("client 缺 bundle_path：设备身份只能由 Server 端签发，不在本地生成")
	}
	bundle, err := admin.LoadBundle(c.BundlePath)
	if err != nil {
		return fmt.Errorf("载入设备 bundle 失败: %w", err)
	}
	res, err := nodeclient.Run(nodeclient.Options{
		Addr:     c.HubAddr,
		Bundle:   bundle,
		Profile:  "standard",
		Timeout:  30 * time.Second,
		TurnText: text,
		// TLS 只加密：身份仍由 bundle 的 hub_pub/hub_fp 固定，故不在此处做证书链校验。
		TLS:         c.TLS,
		TLSRootCA:   c.TLSRootCA,
	})
	if err != nil {
		return fmt.Errorf("回合失败: %w", err)
	}
	fmt.Fprintf(out, "session/ready session=%s device=%s root=%s caps=%d\n",
		res.SessionID, res.DeviceID, res.Root, len(res.VisibleCaps))
	if text != "" {
		if len(res.Turns) == 0 || res.Turns[0].TurnID == "" {
			return errors.New("回合未应答：intent 已发出但没有 result")
		}
		fmt.Fprintf(out, "turn/result turn=%s reply_len=%d\n%s\n",
			res.TurnID, len(res.Reply), res.Reply)
	}
	return nil
}