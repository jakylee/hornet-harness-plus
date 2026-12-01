// Package hubsvc 的 TLS 接入（P17.2）。
//
// 只做三件事：加载证书、包一层 `tls.Listener`、把证书指纹写进启动日志。
// 不做证书签发与轮换——那是运维侧（自签给内网、正式证书给对外）的职责；
// 进程只回答"我这张证书 SHA256 是多少"，便于与运维台账对账。
package hubsvc

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"net"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/admin"
)

// MinTLSVersion 是本端接受的最低 TLS 版本（§19 安全基线；1.2 是当前浏览器与
// 各语言客户端的公共下限，1.0/1.1 已无合规场景）。
const MinTLSVersion = tls.VersionTLS12

// wrapTLS 在已绑定的 TCP 监听上包一层 TLS。
//
// 包在 listener 上而不是每条连接上：这样"TLS 生效后明文不可用"是结构性的——
// 明文客户端的第一条记录会死在 TLS 握手，根本到不了业务解帧。
func wrapTLS(ln net.Listener, cfg *admin.TLSConfig) (net.Listener, string, error) {
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, "", fmt.Errorf("加载 TLS 证书失败（cert=%s key=%s）: %w", cfg.CertFile, cfg.KeyFile, err)
	}
	if len(cert.Certificate) == 0 {
		return nil, "", fmt.Errorf("TLS 证书链为空")
	}
	sum := sha256.Sum256(cert.Certificate[0])
	fp := "sha256:" + hex.EncodeToString(sum[:])
	tc := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   MinTLSVersion,
	}
	return tls.NewListener(ln, tc), fp, nil
}
