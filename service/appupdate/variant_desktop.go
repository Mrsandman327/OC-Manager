//go:build !server

package appupdate

// appAssetPrefix 是桌面版更新资产文件名前缀（发布资产：oc-manager-...）。
const appAssetPrefix = "oc-manager"

// wantAssetPrefix 固定发布约定里的字面前缀，供测试校验命名约定（避免测试完全由 appAssetPrefix 推导）。
const wantAssetPrefix = "oc-manager"
