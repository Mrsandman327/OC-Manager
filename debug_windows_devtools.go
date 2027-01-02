//go:build devtools && windows && !server

package main

import "github.com/wailsapp/wails/v3/pkg/application"

// 调试版：给 WebView2 打开远程调试端口，供外部 CDP/DevTools 连接。
// 只在带 devtools build tag 的 Windows 构建中生效，正式发布不包含。
var debugWindowsOptions = application.WindowsOptions{
	AdditionalBrowserArgs: []string{
		// 9222 落在 Windows 保留端口区间（9124-9223），bind 会报 WSAEACCES，
		// 改用不在排除列表里的 9800；如将来复发，用 netsh 查排除范围后再换。
		"--remote-debugging-port=9800",
		// WebView2 新版要求显式放行来源，否则 CDP 连接会被拒
		"--remote-allow-origins=*",
	},
}
