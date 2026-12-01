//go:build !windows

package main

import "fmt"

func main() {
	fmt.Println("winlock spike 仅支持 windows；请在 Windows 实机运行。")
}
