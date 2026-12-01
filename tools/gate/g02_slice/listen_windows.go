//go:build windows

package main

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// listeningTCP 返回指定 PID 在 TCP LISTENING 状态的本地地址。
// 用 netstat 而不是 PowerShell，避免门禁依赖额外的 shell 启动。
func listeningTCP(pid int) ([]string, error) {
	out, err := exec.Command("netstat", "-ano", "-p", "tcp").Output()
	if err != nil {
		return nil, fmt.Errorf("netstat 失败: %w", err)
	}
	var addrs []string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 5 || !strings.EqualFold(f[3], "LISTENING") {
			continue
		}
		p, err := strconv.Atoi(f[4])
		if err == nil && p == pid {
			addrs = append(addrs, f[1])
		}
	}
	return addrs, nil
}
