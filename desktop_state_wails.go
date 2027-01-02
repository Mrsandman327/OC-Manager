//go:build !server

package main

import (
	"sync"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// desktopState 桌面版（Wails）专有字段由本文件提供，
// 服务版在 desktop_state_server.go 中提供同名空结构，让 App 结构体无需 build tag。
type desktopState struct {
	app *application.App // v3 应用引用（由 main 注入），供事件/对话框/浏览器调用

	// 文件浏览器「独立窗口」登记表：Ctrl+Shift+X 隐藏/显示主窗口时需要一并处理。
	// 这些窗口由 OpenFileBrowserWindow 创建，不在主窗口的父子关系里，
	// 所以主窗口 Hide/Show 不会自动带上它们。
	fileBrowserMu   sync.Mutex
	fileBrowserWins map[*application.WebviewWindow]struct{}
}
