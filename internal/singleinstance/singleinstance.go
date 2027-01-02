// Package singleinstance 提供跨平台的单实例文件锁。
//
// 桌面版和服务版共用同一个数据目录（<exeDir>/agentdatas）下的锁文件
// runtime/oc-manager.lock：同一份数据目录同一时间只允许一个 OC Manager
// 进程在运行（桌面版之间、服务版之间、桌面版与服务版之间都互斥）。
//
// 桌面↔桌面的第二次启动仍由 Wails 的 SingleInstance 机制唤起并聚焦已有窗口
// （Wails 在 application.New 中同步检测并 os.Exit）；跨形态冲突由本锁拦截，
// 另一个实例直接报错退出。
package singleinstance

import (
	"errors"
	"os"
	"path/filepath"
)

// ErrAlreadyRunning 表示同一数据目录下已有 OC Manager 进程持有实例锁。
var ErrAlreadyRunning = errors.New("已有 OC Manager 实例正在运行")

// lockRelPath 是锁文件相对 agentdatas 根目录的路径（runtime 目录随便携目录一并创建）。
const lockRelPath = "runtime/oc-manager.lock"

// Lock 是持有中的实例锁。进程退出时操作系统会自动释放，不依赖显式 Release；
// 正常退出路径仍应调用 Release 以便尽早释放锁。
type Lock struct {
	file *os.File
}

// Acquire 以非阻塞方式尝试获取 dataRoot（agentdatas 根目录）下的实例锁。
// 获取成功返回持有的 *Lock；锁已被其他进程持有时返回 ErrAlreadyRunning。
func Acquire(dataRoot string) (*Lock, error) {
	if dataRoot == "" {
		return nil, errors.New("数据目录为空，无法获取实例锁")
	}
	path := filepath.Join(dataRoot, filepath.FromSlash(lockRelPath))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	// 不删除锁文件：锁状态由操作系统的文件锁决定，文件本身可以长期保留；
	// 删文件反而会让两个进程分别锁住不同的 inode，破坏互斥。
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	locked, err := tryLockFile(f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !locked {
		_ = f.Close()
		return nil, ErrAlreadyRunning
	}
	return &Lock{file: f}, nil
}

// Release 释放实例锁并关闭文件句柄；可重复调用。
func (l *Lock) Release() {
	if l == nil || l.file == nil {
		return
	}
	_ = unlockFile(l.file)
	_ = l.file.Close()
	l.file = nil
}
