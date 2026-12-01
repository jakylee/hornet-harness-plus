//go:build !linux

package main

import "fmt"

func main() {
	fmt.Println("unixlock spike 仅支持 linux；请在 Linux 实机运行。")
}
