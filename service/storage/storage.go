// Package storage 负责统计应用存储占用，并清理可安全删除的缓存/日志/备份。
//
// 统计范围覆盖 exe 所在目录（bin-win/amd64）下的全部内容，
// 但只有 Cleanable=true 的类别允许删除；会话数据库、快照、配置等一律不碰。
package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Item 是存储统计中的一个类别。
type Item struct {
	Key       string `json:"key"`       // 清理时的标识
	Label     string `json:"label"`     // 显示名称
	Bytes     int64  `json:"bytes"`     // 占用字节
	Cleanable bool   `json:"cleanable"` // 是否允许清理
	Note      string `json:"note"`      // 说明（清理影响）
}

// Usage 是一次完整统计的结果。
type Usage struct {
	Root        string `json:"root"`        // 统计根目录
	Items       []Item `json:"items"`       // 全部分类
	Total       int64  `json:"total"`       // 合计占用
	Reclaimable int64  `json:"reclaimable"` // 可回收合计
}

// ClearResult 是单个类别的清理结果。
type ClearResult struct {
	Key    string   `json:"key"`
	Label  string   `json:"label"`
	Freed  int64    `json:"freed"`
	Failed []string `json:"failed"` // 删除失败的文件（被占用等）
}

// 各类别的相对路径。清理时只允许这些 key。
const (
	keySession   = "session"   // data/opencode 的数据库/快照/存储
	keyRuntime   = "runtime"   // tools/opencode.exe
	keyProgram   = "program"   // oc-manager.exe
	keyConfig    = "config"    // agentdatas/config + state
	keyCache     = "cache"     // agentdatas/cache
	keyBackup    = "backup"    // tools/opencode.exe.bak
	keyUpdate    = "update"    // tools/.update
	keyTmp       = "tmp"       // agentdatas/tmp
	keyLogs      = "logs"      // log/ + agentdatas/log + data/opencode/log
	keyShell     = "shell"     // data/opencode/shell
	keyOther     = "other"     // 其余未归类的文件
)

// firstExisting 返回第一个存在的路径；都不存在时返回第一个候选。
func firstExisting(paths ...string) string {
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if len(paths) > 0 {
		return paths[0]
	}
	return ""
}

// dirSize 递归统计目录或文件大小，忽略读取错误。
func pathSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	if !info.IsDir() {
		return info.Size()
	}
	var total int64
	_ = filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, e := d.Info(); e == nil {
			total += fi.Size()
		}
		return nil
	})
	return total
}

// Scan 统计 root 下各分类的占用。
func Scan(root string) Usage {
	usage := Usage{Root: root}

	sessionDirs := []string{
		filepath.Join(root, "agentdatas", "data", "opencode", "opencode.db"),
		filepath.Join(root, "agentdatas", "data", "opencode", "opencode.db-wal"),
		filepath.Join(root, "agentdatas", "data", "opencode", "opencode.db-shm"),
		filepath.Join(root, "agentdatas", "data", "opencode", "snapshot"),
		filepath.Join(root, "agentdatas", "data", "opencode", "storage"),
		filepath.Join(root, "agentdatas", "data", "opencode", "repos"),
		filepath.Join(root, "agentdatas", "data", "opencode", "tool-output"),
		filepath.Join(root, "agentdatas", "data", "opencode", "artifacts"),
		filepath.Join(root, "agentdatas", "data", "opentui"),
		filepath.Join(root, "agentdatas", "data", "browse"),
		filepath.Join(root, "agentdatas", "data", "oh-my-opencode"),
	}
	var sessionBytes int64
	for _, p := range sessionDirs {
		sessionBytes += pathSize(p)
	}

	// 不同平台的可执行文件名不同：Windows 带 .exe，Linux/macOS 不带
	runtimePath := firstExisting(
		filepath.Join(root, "tools", "opencode.exe"),
		filepath.Join(root, "tools", "opencode"),
	)
	// 程序自身同样按目录查找，跨目录统计（如检查另一个构建输出）时也能对上
	selfPath := firstExisting(
		filepath.Join(root, "oc-manager.exe"),
		filepath.Join(root, "oc-manager"),
	)

	usage.Items = []Item{
		{Key: keySession, Label: "会话数据", Bytes: sessionBytes, Cleanable: false, Note: "数据库、快照、会话存储，删除会丢失历史会话"},
		{Key: keyRuntime, Label: "opencode 运行时", Bytes: pathSize(runtimePath), Cleanable: false, Note: "当前正在使用的 opencode 程序"},
		{Key: keyProgram, Label: "本程序", Bytes: pathSize(selfPath), Cleanable: false, Note: "OC Manager 可执行文件"},
		{Key: keyConfig, Label: "配置与状态", Bytes: pathSize(filepath.Join(root, "agentdatas", "config")) + pathSize(filepath.Join(root, "agentdatas", "state")), Cleanable: false, Note: "服务地址、密码、界面偏好等"},
		{Key: keyCache, Label: "缓存", Bytes: pathSize(filepath.Join(root, "agentdatas", "cache")), Cleanable: true, Note: "npm / bun 包缓存，清理后下次使用会重新下载"},
		{Key: keyBackup, Label: "旧版本备份", Bytes: pathSize(filepath.Join(root, "tools", "opencode.exe.bak")), Cleanable: true, Note: "上一次升级留下的 opencode 备份"},
		{Key: keyUpdate, Label: "更新缓存", Bytes: pathSize(filepath.Join(root, "tools", ".update")), Cleanable: true, Note: "升级过程下载的安装包"},
		{Key: keyTmp, Label: "临时文件", Bytes: pathSize(filepath.Join(root, "agentdatas", "tmp")), Cleanable: true, Note: "运行期临时目录"},
		{Key: keyLogs, Label: "运行日志", Bytes: pathSize(filepath.Join(root, "log")) + pathSize(filepath.Join(root, "agentdatas", "log")) + pathSize(filepath.Join(root, "agentdatas", "data", "opencode", "log")), Cleanable: true, Note: "历史日志文件"},
		{Key: keyShell, Label: "shell 输出", Bytes: pathSize(filepath.Join(root, "agentdatas", "data", "opencode", "shell")), Cleanable: true, Note: "工具执行的输出缓存"},
	}

	// 剩余未归类文件（vault、configs、lnk、tools 下其他文件等）
	classified := filepath.Join(root, "agentdatas", "cache")
	_ = classified
	var total int64
	for _, it := range usage.Items {
		total += it.Bytes
	}
	// 用整体大小减去已知分类，得到未归类部分
	allSize := pathSize(root)
	other := allSize - total
	if other < 0 {
		other = 0
	}
	usage.Items = append(usage.Items, Item{Key: keyOther, Label: "其他文件", Bytes: other, Cleanable: false, Note: "未归类的其余文件"})
	total += other

	usage.Total = total
	for _, it := range usage.Items {
		if it.Cleanable {
			usage.Reclaimable += it.Bytes
		}
	}
	return usage
}

// Clear 清理指定 key 的类别。只处理 Cleanable 的类别，其余返回错误。
func Clear(root string, keys []string) ([]ClearResult, error) {
	allowed := map[string]string{
		keyCache:  "缓存",
		keyBackup: "旧版本备份",
		keyUpdate: "更新缓存",
		keyTmp:    "临时文件",
		keyLogs:   "运行日志",
		keyShell:  "shell 输出",
	}

	var results []ClearResult
	for _, key := range keys {
		label, ok := allowed[key]
		if !ok {
			return results, fmt.Errorf("不允许清理的类别: %s", key)
		}
		res := ClearResult{Key: key, Label: label}
		var targets []string
		clearContents := false

		switch key {
		case keyCache:
			targets = []string{filepath.Join(root, "agentdatas", "cache")}
			clearContents = true
		case keyBackup:
			targets = []string{
				filepath.Join(root, "tools", "opencode.exe.bak"),
				filepath.Join(root, "tools", "opencode.bak"),
			}
		case keyUpdate:
			targets = []string{filepath.Join(root, "tools", ".update")}
		case keyTmp:
			targets = []string{filepath.Join(root, "agentdatas", "tmp")}
			clearContents = true
		case keyLogs:
			targets = []string{
				filepath.Join(root, "log"),
				filepath.Join(root, "agentdatas", "log"),
				filepath.Join(root, "agentdatas", "data", "opencode", "log"),
			}
			clearContents = true
		case keyShell:
			targets = []string{filepath.Join(root, "agentdatas", "data", "opencode", "shell")}
			clearContents = true
		}

		for _, target := range targets {
			// 安全校验：目标必须位于 root 内
			absRoot, errRoot := filepath.Abs(root)
			absTarget, errTarget := filepath.Abs(target)
			if errRoot == nil && errTarget == nil {
				rel, errRel := filepath.Rel(absRoot, absTarget)
				if errRel != nil || strings.HasPrefix(rel, "..") {
					res.Failed = append(res.Failed, target+": 路径越界")
					continue
				}
			}

			if clearContents {
				entries, err := os.ReadDir(target)
				if err != nil {
					if !os.IsNotExist(err) {
						res.Failed = append(res.Failed, target+": "+err.Error())
					}
					continue
				}
				for _, e := range entries {
					p := filepath.Join(target, e.Name())
					before := pathSize(p)
					if err := os.RemoveAll(p); err != nil {
						res.Failed = append(res.Failed, p+": "+err.Error())
						continue
					}
					res.Freed += before
				}
			} else {
				before := pathSize(target)
				if _, err := os.Stat(target); err == nil {
					if err := os.RemoveAll(target); err != nil {
						res.Failed = append(res.Failed, target+": "+err.Error())
						continue
					}
					res.Freed += before
				}
			}
		}
		results = append(results, res)
	}
	return results, nil
}

// Root 返回当前可执行文件所在目录，作为统计和清理的基准。
func Root() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Dir(exe), nil
}
