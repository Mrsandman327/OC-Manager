//go:build server

package main

import "oc-manager/internal/logger"

// 本文件是纯服务版（-tags server）对桌面宿主能力的空实现，
// 与 desktop_wails.go 的方法集合一一对应，保证 app.go 与 AppCall 分发层无需区分构建形态。

// requestQuit 服务版：通过 main_server 注入的 quitFn 取消根 context，走优雅退出流程。
func (a *App) requestQuit() {
	if a.quitFn != nil {
		a.quitFn()
	}
}

// OpenURL 服务版没有 Wails 浏览器桥：外部链接空操作（前端 Web 端由浏览器自行打开）。
func (a *App) OpenURL(url string) {}

// pickDirectory 服务版没有原生目录对话框：返回空路径，前端 Web 端改用页面内目录选择器。
func (a *App) pickDirectory(title, start string) (string, error) {
	return "", nil
}

// pickFiles 服务版没有原生文件对话框：返回空，附件选择由浏览器端处理。
func (a *App) pickFiles(title, start string) ([]string, error) {
	return nil, nil
}

// OpenFileBrowserWindow 服务版没有原生窗口：Web 端由前端 window.open 新标签页打开文件浏览器。
func (a *App) OpenFileBrowserWindow(rootDir string, withGit bool) {
	logger.Printf("[popout] 服务版无原生窗口，忽略 OpenFileBrowserWindow 请求: root=%q git=%v", rootDir, withGit)
}
