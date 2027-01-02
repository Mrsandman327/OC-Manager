package main

import "embed"

// 前端静态资源：桌面版与纯服务版共用同一份 embed。
// 桌面端由 Wails 的 AssetFileServerFS 提供；服务版由 service/web 的 HTTP 服务提供。
//
//go:embed all:frontend/dist
var assets embed.FS
