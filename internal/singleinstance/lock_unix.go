//go:build !windows

package singleinstance

import (
	"errors"
	"os"
	"syscall"
)

// tryLockFile 在 Unix（Linux / macOS）上用 flock 尝试获取独占锁（非阻塞）。
// 返回 (false, nil) 表示锁已被其他进程持有。
func tryLockFile(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return true, nil
	}
	// LOCK_NB 争用失败时返回 EWOULDBLOCK（与 EAGAIN 是同一个值）。
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return false, nil
	}
	return false, err
}

// unlockFile 释放 flock 持有的锁。
func unlockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
