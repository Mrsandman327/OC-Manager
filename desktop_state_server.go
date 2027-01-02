//go:build server

package main

// desktopState 服务版没有 Wails 应用与原生窗口，只保留一个退出触发器。
type desktopState struct {
	// quitFn 由 main_server 注入：收到退出类 AppCall（如 ApplyAppUpdate）时
	// 取消根 context，让主循环走统一的优雅退出流程。
	quitFn func()
}
