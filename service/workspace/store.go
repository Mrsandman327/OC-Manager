package workspace

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"oc-manager/internal/portable"
)

const (
	// localWorkspaceID 是本机工作区的固定 ID。
	localWorkspaceID = "local"
	// localWorkspaceName 是本机工作区的显示名。
	localWorkspaceName = "本机工作区"
	// storeFileName 是远端工作区配置文件名。
	storeFileName = "workspaces.json"
)

// nodeConfig 是持久化的远端节点配置。
// 访问密码仅保存在本机配置目录（文件权限 0600），不返回给前端。
type nodeConfig struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	URL      string `json:"url"`
	Password string `json:"password"`
}

// storeFile 是 workspaces.json 的根结构。
type storeFile struct {
	Remotes []nodeConfig `json:"remotes"`
}

// Store 负责读写本地工作区配置文件。
type Store struct {
	path string
	mu   sync.Mutex
}

// NewStore 创建存储；dir 为空时使用默认配置目录。
func NewStore(dir string) *Store {
	if dir == "" {
		dir = defaultStoreDir()
	}
	return &Store{path: filepath.Join(dir, storeFileName)}
}

// defaultStoreDir 返回默认配置目录：
// 便携模式使用便携 state 目录，否则使用用户配置目录（与隧道身份目录规则一致）。
func defaultStoreDir() string {
	if state := portable.StateHome(); state != "" {
		return state
	}
	if cfg, err := os.UserConfigDir(); err == nil && cfg != "" {
		return filepath.Join(cfg, "oc-manager")
	}
	if cache, err := os.UserCacheDir(); err == nil && cache != "" {
		return filepath.Join(cache, "oc-manager")
	}
	return filepath.Join(os.TempDir(), "oc-manager")
}

// Load 读取远端节点配置；文件不存在视为空列表。
func (s *Store) Load() ([]nodeConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取工作区配置失败: %w", err)
	}
	var f storeFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("解析工作区配置失败: %w", err)
	}
	return f.Remotes, nil
}

// Save 保存远端节点配置（目录 0700、文件 0600）。
func (s *Store) Save(remotes []nodeConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("创建工作区配置目录失败: %w", err)
	}
	data, err := json.MarshalIndent(storeFile{Remotes: remotes}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	// 原子写入：先写同目录临时文件（0600），再重命名覆盖目标文件，
	// 避免异常中断留下半截 JSON 导致全部远端配置无法读取。
	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, ".workspaces-*.tmp")
	if err != nil {
		return fmt.Errorf("写入工作区配置失败: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写入工作区配置失败: %w", err)
	}
	_ = tmp.Chmod(0o600)
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("写入工作区配置失败: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("写入工作区配置失败: %w", err)
	}
	// Windows 上 Chmod 可能不生效，尽力而为；Unix 下确保权限为 0600。
	_ = os.Chmod(s.path, 0o600)
	return nil
}

// newNodeID 生成远端工作区随机 ID（ws_ + 16 位十六进制）。
func newNodeID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("ws_%d", time.Now().UnixNano())
	}
	return "ws_" + hex.EncodeToString(buf)
}
