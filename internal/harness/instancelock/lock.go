// Package instancelock 提供同一工作目录的单实例排他。
//
// 只靠文件存在与否不算锁：进程崩溃会留下文件，替换锁文件又能骗过路径判断。
// 因此这里同时做两件事——句柄排他（Unix flock / Windows 共享模式 0），
// 以及「句柄与路径是否同一实体」的校验（Unix dev/ino，Windows 卷序列号 + 文件索引）。
package instancelock

import (
	"errors"
	"fmt"
	"os"
)

var (
	ErrAlreadyLocked = errors.New("实例锁已被占用：同一工作目录只允许一个同形态实例")
	ErrEntityChanged = errors.New("锁文件已被替换或删除，实例唯一性无法保证")
)

// Lock 是已持有的实例锁。
type Lock struct {
	path string
	f    *os.File
}

// Acquire 取排他锁；已被占用时返回 ErrAlreadyLocked，不退化为「等等再看」。
func Acquire(path string) (*Lock, error) {
	f, err := openExclusive(path)
	if err != nil {
		return nil, err
	}
	return &Lock{path: path, f: f}, nil
}

// Path 返回锁文件路径。
func (l *Lock) Path() string { return l.path }

// Verify 复核锁文件与已持句柄仍是同一实体。
func (l *Lock) Verify() error {
	ok, err := entityMatches(l.f, l.path)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrEntityChanged, err)
	}
	if !ok {
		return ErrEntityChanged
	}
	return nil
}

// Release 释放锁。调用方应保证释放后不再写业务数据。
func (l *Lock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := closeExclusive(l.f)
	l.f = nil
	return err
}
