package skillhub

// install.go：把技能市场压缩包安全解压到 <agentdatas>/data/skillhub。
//
// 安全约束：
//   - 拒绝绝对路径、盘符、.. 路径穿越；
//   - 条目数与解压总大小上限；
//   - 必须包含 SKILL.md；
//   - 先解压到临时目录，校验通过后再改名，失败不留半成品。

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"oc-manager/internal/portable"
)

const (
	maxExtractBytes = 256 << 20
	maxEntries      = 5000
)

// InstallResult 是安装结果，返回给前端展示。
type InstallResult struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Dir      string `json:"dir"`
	Files       int    `json:"files"`
	Bytes       int64  `json:"bytes"`
	Revision    string `json:"revision"`
	EnableError string `json:"enable_error,omitempty"`
}

// InstallRoot 返回技能市场安装根目录：<agentdatas>/data/skillhub。
func InstallRoot() string {
	root := portable.Root()
	if root == "" {
		return ""
	}
	return filepath.Join(root, "data", "skillhub")
}

// DirName 把技能 id 转成目录名：@作者/技能名 -> 作者--技能名。
func DirName(id string) string {
	id = strings.TrimPrefix(strings.TrimSpace(id), "@")
	id = strings.ReplaceAll(id, "/", "--")
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r > 127 {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		name = "skill"
	}
	return name
}

// InstallDir 返回技能安装后的目录（未安装时也返回预期路径）。
func InstallDir(id string) string {
	root := InstallRoot()
	if root == "" {
		return ""
	}
	return filepath.Join(root, DirName(id))
}

// IsInstalled 判断技能是否已安装（目录存在且含 SKILL.md）。
func IsInstalled(id string) bool {
	dir := InstallDir(id)
	if dir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, "SKILL.md"))
	return err == nil
}

// Install 下载并解压技能到 skillhub 目录；已存在同名目录时报错，不覆盖。
func Install(ctx context.Context, id, revision string) (*InstallResult, error) {
	norm, err := NormalizeID(id)
	if err != nil {
		return nil, err
	}
	root := InstallRoot()
	if root == "" {
		return nil, errors.New("无法确定便携数据目录")
	}
	dirName := DirName(norm)
	target := filepath.Join(root, dirName)
	if _, err := os.Stat(target); err == nil {
		return nil, fmt.Errorf("技能「%s」已安装：%s", dirName, target)
	}
	client := NewClient()
	data, err := client.DownloadArchive(ctx, norm, revision)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("创建技能市场目录失败：%w", err)
	}
	tmp, err := os.MkdirTemp(root, ".install-*")
	if err != nil {
		return nil, fmt.Errorf("创建临时目录失败：%w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tmp)
		}
	}()
	files, total, err := extractZip(data, tmp)
	if err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, target); err != nil {
		return nil, fmt.Errorf("移动技能目录失败：%w", err)
	}
	cleanup = false
	rev := strings.TrimSpace(revision)
	if rev == "" {
		rev = "master"
	}
	return &InstallResult{ID: norm, Name: dirName, Dir: target, Files: files, Bytes: total, Revision: rev}, nil
}

// safeEntryName 规范化 zip 内路径，拒绝路径穿越与绝对路径。
func safeEntryName(raw string) (string, error) {
	name := strings.ReplaceAll(raw, "\\", "/")
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil
	}
	if strings.HasPrefix(name, "/") || strings.Contains(name, ":") {
		return "", fmt.Errorf("压缩包包含不安全的路径：%s", raw)
	}
	clean := path.Clean(name)
	if clean == "." {
		return "", nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("压缩包包含不安全的路径：%s", raw)
	}
	return clean, nil
}

// extractZip 解压到 dest，返回文件数与总字节数。
func extractZip(data []byte, dest string) (int, int64, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return 0, 0, fmt.Errorf("技能压缩包无法解析：%w", err)
	}
	if len(zr.File) == 0 {
		return 0, 0, errors.New("技能压缩包为空")
	}
	if len(zr.File) > maxEntries {
		return 0, 0, errors.New("技能压缩包条目过多")
	}

	// 判断是否所有条目都在同一顶层目录下（压缩包常见结构）；是则剥离该层。
	top := ""
	single := true
	for _, f := range zr.File {
		name, err := safeEntryName(f.Name)
		if err != nil {
			return 0, 0, err
		}
		if name == "" {
			continue
		}
		parts := strings.Split(name, "/")
		if !f.FileInfo().IsDir() && len(parts) == 1 {
			single = false
			break
		}
		if top == "" {
			top = parts[0]
		} else if top != parts[0] {
			single = false
			break
		}
	}
	prefix := ""
	if single && top != "" {
		prefix = top + "/"
	}

	files := 0
	var total int64
	hasSkill := false
	for _, f := range zr.File {
		name, err := safeEntryName(f.Name)
		if err != nil {
			return 0, 0, err
		}
		if name == "" {
			continue
		}
		rel := name
		if prefix != "" {
			if !strings.HasPrefix(name, prefix) {
				continue
			}
			rel = strings.TrimPrefix(name, prefix)
			if rel == "" {
				continue
			}
		}
		if rel == "SKILL.md" {
			hasSkill = true
		}
		fp := filepath.Join(dest, filepath.FromSlash(rel))
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(fp, 0o755); err != nil {
				return 0, 0, err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
			return 0, 0, err
		}
		rc, err := f.Open()
		if err != nil {
			return 0, 0, err
		}
		out, err := os.OpenFile(fp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			rc.Close()
			return 0, 0, err
		}
		n, copyErr := io.Copy(out, io.LimitReader(rc, maxExtractBytes-total+1))
		out.Close()
		rc.Close()
		if copyErr != nil {
			return 0, 0, copyErr
		}
		total += n
		if total > maxExtractBytes {
			return 0, 0, errors.New("技能压缩包解压后超过 256MB 限制")
		}
		files++
	}
	if !hasSkill {
		return 0, 0, errors.New("技能压缩包缺少 SKILL.md")
	}
	return files, total, nil
}
