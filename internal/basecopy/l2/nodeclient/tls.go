// nodeclient 的拨号层（P17.2）：明文与 TLS 的唯一分叉点。
//
// 为什么 TLS 不负责身份：Hub 的身份在握手层已由 `challenge.hub_sig` + `hub_pub` +
// `hub_fp` 三重固定（`enroll` 下发的指纹是人能核对的那一层）。TLS 证书只证明"这条
// 线缆的对面持有某张私钥"，与 hub 的长期身份是两套材料；把身份判定压在证书上，
// 会让"换证书"变成一次重新入网。故默认跳过证书链校验、由 `hub_fp` 兜底；
// 有正式 CA 的部署可用 `TLSRootCA` 打开证书链校验，两者不冲突。
package nodeclient

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"strings"
)

// dialHub 按 Options.TLS 选择明文或 TLS 连接。
func dialHub(o Options) (net.Conn, error) {
	if !o.TLS {
		return net.DialTimeout("tcp", o.Addr, o.Timeout)
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	host := o.TLSServerName
	if host == "" {
		if h, _, err := net.SplitHostPort(o.Addr); err == nil {
			host = h
		}
	}
	cfg.ServerName = host
	if o.TLSRootCA == "" {
		// 自签内网部署：只加密，不校验证书链；身份由 hub_fp 固定（见文件头）。
		cfg.InsecureSkipVerify = true
	} else {
		raw, err := os.ReadFile(o.TLSRootCA)
		if err != nil {
			return nil, fmt.Errorf("读 TLS CA 失败（%s）: %w", o.TLSRootCA, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(raw) {
			return nil, fmt.Errorf("TLS CA 里没有可用证书（%s）", o.TLSRootCA)
		}
		cfg.RootCAs = pool
	}
	d := &net.Dialer{Timeout: o.Timeout}
	conn, err := tls.DialWithDialer(d, "tcp", o.Addr, cfg)
	if err != nil {
		// 明文客户端连 TLS 端口时，报错常是 "first record does not look like a TLS handshake"，
		// 补一句人话，避免运维把它当成 Hub 挂了。
		if strings.Contains(err.Error(), "first record does not look like a TLS handshake") {
			return nil, fmt.Errorf("TLS 握手失败（该端口只接受 TLS；明文客户端不可用）: %w", err)
		}
		return nil, err
	}
	return conn, nil
}
