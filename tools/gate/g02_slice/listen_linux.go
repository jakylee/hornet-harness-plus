//go:build linux

package main

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// listeningTCP 返回指定 PID 在 TCP LISTEN 状态的本地地址。
func listeningTCP(pid int) ([]string, error) {
	if path, err := exec.LookPath("ss"); err == nil {
		out, err := exec.Command(path, "-ltnp").Output()
		if err == nil {
			return parseSS(string(out), pid), nil
		}
	}
	path, err := exec.LookPath("netstat")
	if err != nil {
		return nil, fmt.Errorf("ss 与 netstat 均不可用")
	}
	out, err := exec.Command(path, "-ltnp").Output()
	if err != nil {
		return nil, fmt.Errorf("netstat 失败: %w", err)
	}
	var addrs []string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 7 || !strings.EqualFold(f[5], "LISTEN") {
			continue
		}
		pidField := strings.SplitN(f[6], "/", 2)[0]
		if p, err := strconv.Atoi(pidField); err == nil && p == pid {
			addrs = append(addrs, f[3])
		}
	}
	return addrs, nil
}

func parseSS(out string, pid int) []string {
	want1 := fmt.Sprintf("pid=%d,", pid)
	want2 := fmt.Sprintf("pid=%d)", pid)
	var addrs []string
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(line, want1) && !strings.Contains(line, want2) {
			continue
		}
		f := strings.Fields(line)
		if len(f) >= 4 {
			addrs = append(addrs, f[3])
		}
	}
	return addrs
}
