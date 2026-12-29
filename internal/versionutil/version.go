// Package versionutil 提供版本号归一化与语义化比较的公共实现。
// 供 opencode 自动更新与 OC Manager 客户端自更新共用，避免两处各写一套比较逻辑。
package versionutil

import (
	"strconv"
	"strings"
)

// Normalize 归一化版本号：去 "v" 前缀、去空白。
// 预发布后缀（如 0.0.0-dev-202609280537）原样保留，交给 Compare 处理。
func Normalize(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	v = strings.TrimPrefix(v, "V")
	return strings.TrimSpace(v)
}

// Parse 解析 "1.2.3-beta.4" → ([1,2,3], "beta.4")。
// 内部先做 Normalize，故 "v2.0.15" 也能正确解析。
// 缺失的段按 0 处理；非数字段（如 "2.0.18-rc1" 里的 "rc1"）截断解析。
func Parse(v string) ([3]int, string) {
	v = Normalize(v)
	var nums [3]int
	rest := v
	if i := strings.IndexAny(rest, "-+"); i >= 0 {
		rest = rest[:i]
	}
	parts := strings.Split(rest, ".")
	for i := 0; i < 3 && i < len(parts); i++ {
		n, err := strconv.Atoi(strings.TrimSpace(parts[i]))
		if err != nil {
			break
		}
		nums[i] = n
	}
	pre := ""
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		pre = v[i+1:]
	}
	return nums, pre
}

// Compare 按语义化版本比较：a<b 返回 -1，a==b 返回 0，a>b 返回 1。
// 预发布版本小于同号正式版本（2.0.0-beta < 2.0.0）。
func Compare(a, b string) int {
	an, ap := Parse(a)
	bn, bp := Parse(b)
	for i := 0; i < 3; i++ {
		if an[i] != bn[i] {
			if an[i] < bn[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case ap == bp:
		return 0
	case ap == "":
		return 1 // a 是正式版，b 是预发布版 → a 更新
	case bp == "":
		return -1
	case ap < bp:
		return -1
	default:
		return 1
	}
}
