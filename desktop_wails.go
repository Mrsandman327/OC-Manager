//go:build !server

package main

import (
	"context"
	"net/url"
	"strings"

	"oc-manager/internal/logger"
	"oc-manager/service/opencode"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

// 本文件集中所有依赖 Wails 的桌面宿主能力（应用引用、事件发射、原生对话框、
// 独立文件浏览器窗口、退出请求）。服务版在 desktop_server.go 提供同名方法的空实现，
// 这样 app.go 不 import Wails，-tags server 可纯 Go 编译。

// setApplication 注入 v3 应用引用（在 application.New 之后、app.Run 之前由 main 调用）。
// 同时把桌面事件发射器注入 service 层，供 SSE 事件转发使用。
func (a *App) setApplication(app *application.App) {
	a.app = app
	opencode.SetDesktopEmitter(&eventEmitter{app: app})
}

// eventEmitter 把 v3 的 Event.Emit 适配为 service 层的 DesktopEmitter 接口。
type eventEmitter struct {
	app *application.App
}

// Emit 实现 opencode.DesktopEmitter：向桌面端（WebView）转发事件。
func (e *eventEmitter) Emit(name string, data ...any) {
	e.app.Event.Emit(name, data...)
}

// ServiceStartup 在应用启动时调用（v3 Service 生命周期，替代 v2 的 OnStartup）。
func (a *App) ServiceStartup(ctx context.Context, options application.ServiceOptions) error {
	a.startBackground(ctx)
	return nil
}

// ServiceShutdown 在应用关闭时调用（v3 Service 生命周期，替代 v2 的 OnShutdown），清理资源。
func (a *App) ServiceShutdown() error {
	a.shutdownCleanup()
	return nil
}

// emitAppReady 在窗口运行时（页面 DOM）就绪后通知前端开始初始化。
// 由 main 包在窗口的 WindowRuntimeReady 事件中调用（替代 v2 的 OnDomReady）。
func (a *App) emitAppReady() {
	if a.app != nil {
		a.app.Event.Emit("app-ready")
	}
}

// requestQuit 请求退出当前应用（桌面端直接调用 Wails Quit；服务版见 desktop_server.go）。
func (a *App) requestQuit() {
	if a.app != nil {
		a.app.Quit()
	}
}

// OpenURL 用系统默认浏览器打开指定 URL（外部链接统一走这里，避免 WebView 导航离开工作台）。
func (a *App) OpenURL(url string) {
	if a.app != nil {
		_ = a.app.Browser.OpenURL(url)
	}
}

// pickDirectory 打开原生目录选择对话框（桌面端）。
// 服务版在 desktop_server.go 返回空路径，由前端 Web 端的页面内目录选择器代替。
func (a *App) pickDirectory(title, start string) (string, error) {
	if a.app == nil {
		return "", nil
	}
	return a.app.Dialog.OpenFile().
		SetTitle(title).
		SetDirectory(start).
		CanChooseDirectories(true).
		CanChooseFiles(false).
		PromptForSingleSelection()
}

// pickFiles 打开原生多选文件对话框（桌面端）。
// 服务版在 desktop_server.go 返回空，由浏览器自己处理附件选择。
func (a *App) pickFiles(title, start string) ([]string, error) {
	if a.app == nil {
		return nil, nil
	}
	return a.app.Dialog.OpenFile().
		SetTitle(title).
		SetDirectory(start).
		CanChooseFiles(true).
		CanChooseDirectories(false).
		PromptForMultipleSelection()
}

// OpenFileBrowserWindow 打开独立的文件浏览器窗口（桌面端 Wails 多窗口）。
// 窗口加载同一份前端资源，通过 URL 参数（?view=filebrowser&root=...&git=1）进入独立窗口模式：
// 前端启动时检测到该参数即自动全屏打开文件浏览器。浏览器（Web）端由前端直接 window.open 新标签页实现。
func (a *App) OpenFileBrowserWindow(rootDir string, withGit bool) {
	logger.Printf("[popout] OpenFileBrowserWindow 被调用: root=%q git=%v appNil=%v", rootDir, withGit, a.app == nil)
	if a.app == nil || strings.TrimSpace(rootDir) == "" {
		logger.Printf("[popout] 参数无效（app 为空或 rootDir 为空），跳过创建")
		return
	}
	url := "/?view=filebrowser&root=" + url.QueryEscape(rootDir)
	if withGit {
		url += "&git=1"
	}
	// 初始尺寸用保守值：窗口创建前拿不到可靠的屏幕信息，若直接按大尺寸创建，
	// 在 1366×768 这类小屏上会超出屏幕。真正的自适应在 WindowRuntimeReady 之后进行。
	win := a.app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:     "文件浏览 - " + rootDir,
		Width:     900,
		Height:    600,
		MinWidth:  720,
		MinHeight: 480,
		URL:       url,
		// 独立窗口是单独的 WebView，主窗口的 F12 绑定管不到这里，单独补一份
		KeyBindings: map[string]func(window application.Window){
			"F12": func(w application.Window) {
				w.OpenDevTools()
			},
			"ctrl+shift+i": func(w application.Window) {
				w.OpenDevTools()
			},
		},
	})
	// 页面就绪后按「该窗口所在屏幕」的工作区调整尺寸并居中，避免小屏超出、大屏过小。
	// 文件浏览器比主窗口需要更宽的内容区（文件树 + 预览），因此采用更高的宽高占比。
	win.OnWindowEvent(events.Common.WindowRuntimeReady, func(event *application.WindowEvent) {
		adaptWindowToScreen(win, 0.85, 0.88, 720, 480, 1800, 1100)
	})
	// 登记到独立窗口表：Ctrl+Shift+X 隐藏/显示主窗口时，这些窗口需要一起处理。
	a.trackFileBrowserWindow(win)
	logger.Printf("[popout] 窗口已创建: id=%d url=%s", win.ID(), url)
}

// trackFileBrowserWindow 登记文件浏览器独立窗口，并在窗口关闭时移除。
// 窗口由 a.app.Window.NewWithOptions 创建，与主窗口没有父子关系，
// 因此必须自行维护列表，Ctrl+Shift+X 才能同步隐藏/恢复。
func (a *App) trackFileBrowserWindow(win *application.WebviewWindow) {
	if win == nil {
		return
	}
	a.fileBrowserMu.Lock()
	if a.fileBrowserWins == nil {
		a.fileBrowserWins = make(map[*application.WebviewWindow]struct{})
	}
	a.fileBrowserWins[win] = struct{}{}
	a.fileBrowserMu.Unlock()

	win.OnWindowEvent(events.Common.WindowClosing, func(event *application.WindowEvent) {
		a.fileBrowserMu.Lock()
		delete(a.fileBrowserWins, win)
		a.fileBrowserMu.Unlock()
	})
}

// HideFileBrowserWindows 隐藏所有已登记的文件浏览器独立窗口。
// 由全局快捷键 Ctrl+Shift+X 在隐藏主窗口时调用。
func (a *App) HideFileBrowserWindows() {
	a.fileBrowserMu.Lock()
	wins := make([]*application.WebviewWindow, 0, len(a.fileBrowserWins))
	for win := range a.fileBrowserWins {
		wins = append(wins, win)
	}
	a.fileBrowserMu.Unlock()
	for _, win := range wins {
		// IsVisible 对已销毁窗口返回 false，顺带挡掉「刚关闭、登记还没来得及移除」的窗口：
		// WebviewWindow.Hide 内部没有销毁检查，对已销毁窗口调用会出问题。
		if win.IsVisible() {
			win.Hide()
		}
	}
}

// ShowFileBrowserWindows 恢复所有已登记的文件浏览器独立窗口。
// 由全局快捷键 Ctrl+Shift+X 在显示主窗口时调用。
func (a *App) ShowFileBrowserWindows() {
	a.fileBrowserMu.Lock()
	wins := make([]*application.WebviewWindow, 0, len(a.fileBrowserWins))
	for win := range a.fileBrowserWins {
		wins = append(wins, win)
	}
	a.fileBrowserMu.Unlock()
	for _, win := range wins {
		win.Show()
	}
}
