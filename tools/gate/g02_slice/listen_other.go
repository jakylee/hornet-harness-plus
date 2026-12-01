//go:build !windows && !linux

package main

import "fmt"

func listeningTCP(pid int) ([]string, error) {
	return nil, fmt.Errorf("监听探测仅支持 windows / linux，当前平台未实现")
}
