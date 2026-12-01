package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/admin"
	"github.com/jakylee/hornet-harness-plus/internal/harness/config"
)

// runEnroll 在 Server 侧签发一个 Client 的设备身份。
//
// 为什么不做成两步（先生成密钥、再登记）：只生成不登记，客户端连上必被拒；
// 只登记不交付 bundle，私钥就留在了 Server 上。两者都不允许分步执行。
func runEnroll(args []string) int {
	f, err := parseEnroll(args)
	if err != nil {
		return exitUsage
	}
	serverDir, err := config.ResolveWorkdir(config.ModeServer, f.workdir)
	if err != nil {
		return fail(exitRefused, err)
	}
	if err := config.CheckReady(serverDir, config.ModeServer); err != nil {
		return fail(exitRefused, fmt.Errorf("%w（%s）", err, serverDir))
	}
	scfg, err := config.Load(serverDir)
	if err != nil {
		return fail(exitRefused, err)
	}
	if err := scfg.ValidateFor(config.ModeServer, serverDir); err != nil {
		return fail(exitRefused, err)
	}
	clientDir, err := config.ResolveWorkdir(config.ModeClient, f.clientWorkdir)
	if err != nil {
		return fail(exitRefused, err)
	}
	if err := config.CheckReady(clientDir, config.ModeClient); err != nil {
		return fail(exitRefused, fmt.Errorf("%w（%s）", err, clientDir))
	}

	id, err := admin.LoadOrCreate(scfg.Server.Admin.Keys)
	if err != nil {
		return fail(exitRefused, fmt.Errorf("读取服务器身份失败: %w", err))
	}
	bundle, _, err := admin.Enroll(admin.EnrollOptions{
		KeysDir: scfg.Server.Admin.Keys,
		Name:    f.name,
		HubPub:  id.Pub,
		HubFP:   id.Fingerprint,
		HubAddr: scfg.Server.Admin.Listen,
	})
	if err != nil {
		return fail(exitRefused, fmt.Errorf("签发设备身份失败: %w", err))
	}
	path := filepath.Join(clientDir, "bundle.json")
	if err := admin.SaveBundle(path, bundle); err != nil {
		return fail(exitRefused, fmt.Errorf("写出 bundle 失败: %w", err))
	}
	ccfg, err := config.Load(clientDir)
	if err != nil {
		return fail(exitRefused, err)
	}
	ccfg.Client.HubAddr = bundle.HubAddr
	ccfg.Client.HubFP = bundle.HubFP
	ccfg.Client.BundlePath = path
	if err := config.Save(clientDir, ccfg); err != nil {
		return fail(exitRefused, err)
	}
	fmt.Printf("已签发：device %s\nbundle %s\nhub_fp %s\n", bundle.NodeID, path, bundle.HubFP)
	if err := os.Chmod(path, 0o600); err != nil {
		// Windows 上 chmod 只影响只读位，失败不阻断签发；Unix 上 bundle 权限是身份机密，
		// 设不上就等于把私钥摊开，必须拒发（§3.6 权限条款）。
		if runtime.GOOS != "windows" {
			return fail(exitRefused, fmt.Errorf("设置 bundle 权限失败: %w", err))
		}
	}
	return exitOK
}
