//go:build server

package appupdate

// appAssetPrefix 是服务版更新资产文件名前缀（发布资产：oc-manager-server-...）。
// 服务版与桌面版是不同的二进制（无 Wails/WebView），自更新必须下载对应变体的资产，
// 暂存文件与状态文件也按此前缀区分。
const appAssetPrefix = "oc-manager-server"

// wantAssetPrefix 固定发布约定里的字面前缀，供测试校验命名约定（避免测试完全由 appAssetPrefix 推导）。
const wantAssetPrefix = "oc-manager-server"
