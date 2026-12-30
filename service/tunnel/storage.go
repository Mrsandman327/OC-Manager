package tunnel

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"oc-manager/internal/portable"
)

// 本地隧道身份存储。
//
// 目录布局与官方客户端（opentunnel CLI / TS SDK）一致，方便排查/迁移：
//
//	<dir>/tunnel.json       { id, hostname, route, certificateExpiry }
//	<dir>/token             （0600）
//	<dir>/private-key.pem   （0600，PKCS#8）
//	<dir>/certificate.pem
//	<dir>/chain.pem
//	<dir>/pending.json      { id, hostname, route, csr }（证书申请中）
//
// Unix 下目录 0700、文件 0600；Windows 依赖用户目录 ACL（Chmod 尽力而为）。

const (
	fileTunnelName      = "tunnel.json"
	filePendingName     = "pending.json"
	fileTokenName       = "token"
	filePrivateKeyName  = "private-key.pem"
	fileCertificateName = "certificate.pem"
	fileChainName       = "chain.pem"
)

// Identity 是已完成证书签发的隧道身份。
type Identity struct {
	ID                string
	Hostname          string
	Route             string
	Token             string
	PrivateKeyPEM     []byte
	CertificatePEM    []byte
	ChainPEM          []byte
	CertificateExpiry time.Time
}

// PendingIdentity 是已创建隧道但证书尚未签发的中间状态（可断点续配）。
type PendingIdentity struct {
	ID            string
	Hostname      string
	Route         string
	Token         string
	CSR           string
	PrivateKeyPEM []byte
}

// tunnelMeta 是 tunnel.json 的结构。
type tunnelMeta struct {
	ID                string `json:"id"`
	Hostname          string `json:"hostname"`
	Route             string `json:"route,omitempty"`
	CertificateExpiry string `json:"certificateExpiry"`
}

// pendingMeta 是 pending.json 的结构。
type pendingMeta struct {
	ID       string `json:"id"`
	Hostname string `json:"hostname"`
	Route    string `json:"route,omitempty"`
	CSR      string `json:"csr"`
}

type identityStorage struct {
	dir string
}

func newIdentityStorage(dir string) *identityStorage {
	return &identityStorage{dir: dir}
}

func (s *identityStorage) path(name string) string {
	return filepath.Join(s.dir, name)
}

// StoredPublicURL 返回本机已保存隧道身份的公开访问地址（即使隧道当前未开启也可用）；
// 未保存身份或读取失败时返回空串。用于拒绝把当前本机远程访问地址添加为远端工作区。
func StoredPublicURL() string {
	// 复用 identityStorage 的路径解析，保证与运行时隧道身份文件位置一致
	storage := newIdentityStorage(DefaultDataDir())
	data, err := os.ReadFile(storage.path(fileTunnelName))
	if err != nil {
		return ""
	}
	var meta tunnelMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return ""
	}
	if meta.Hostname == "" || meta.Route == "" {
		return ""
	}
	return PublicURL(meta.Route, meta.Hostname)
}

// loadIdentity 读取本地隧道身份；不存在返回 (nil, nil)；文件不完整返回错误。
func (s *identityStorage) loadIdentity() (*Identity, error) {
	metaBytes, err := os.ReadFile(s.path(fileTunnelName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取隧道身份失败: %w", err)
	}
	var meta tunnelMeta
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		return nil, fmt.Errorf("解析隧道身份失败: %w", err)
	}
	if meta.ID == "" || meta.Hostname == "" {
		return nil, fmt.Errorf("隧道身份文件不完整: 缺少 id/hostname")
	}
	token, err := readTrimmed(s.path(fileTokenName))
	if err != nil {
		return nil, fmt.Errorf("读取隧道 token 失败: %w", err)
	}
	privateKey, err := os.ReadFile(s.path(filePrivateKeyName))
	if err != nil {
		return nil, fmt.Errorf("读取隧道私钥失败: %w", err)
	}
	certificate, err := os.ReadFile(s.path(fileCertificateName))
	if err != nil {
		return nil, fmt.Errorf("读取隧道证书失败: %w", err)
	}
	chain, err := os.ReadFile(s.path(fileChainName))
	if err != nil {
		return nil, fmt.Errorf("读取隧道证书链失败: %w", err)
	}
	var expiry time.Time
	if meta.CertificateExpiry != "" {
		expiry, err = time.Parse(time.RFC3339, meta.CertificateExpiry)
		if err != nil {
			return nil, fmt.Errorf("解析隧道证书到期时间失败: %w", err)
		}
	}
	return &Identity{
		ID:                meta.ID,
		Hostname:          meta.Hostname,
		Route:             meta.Route,
		Token:             token,
		PrivateKeyPEM:     privateKey,
		CertificatePEM:    certificate,
		ChainPEM:          chain,
		CertificateExpiry: expiry,
	}, nil
}

// saveIdentity 保存完整身份，并删除 pending.json（证书签发完成）。
func (s *identityStorage) saveIdentity(id *Identity) error {
	if id == nil {
		return fmt.Errorf("保存隧道身份失败: 身份为空")
	}
	if err := s.ensureDir(); err != nil {
		return err
	}
	meta := tunnelMeta{
		ID:                id.ID,
		Hostname:          id.Hostname,
		Route:             id.Route,
		CertificateExpiry: id.CertificateExpiry.UTC().Format(time.RFC3339),
	}
	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("编码隧道身份失败: %w", err)
	}
	if err := writeFileAtomic(s.path(fileTunnelName), metaBytes, 0o600); err != nil {
		return err
	}
	if err := writeFileAtomic(s.path(fileTokenName), []byte(id.Token+"\n"), 0o600); err != nil {
		return err
	}
	if err := writeFileAtomic(s.path(filePrivateKeyName), id.PrivateKeyPEM, 0o600); err != nil {
		return err
	}
	if err := writeFileAtomic(s.path(fileCertificateName), id.CertificatePEM, 0o600); err != nil {
		return err
	}
	if err := writeFileAtomic(s.path(fileChainName), id.ChainPEM, 0o600); err != nil {
		return err
	}
	_ = os.Remove(s.path(filePendingName))
	return nil
}

// loadPending 读取证书申请中的中间身份；不存在返回 (nil, nil)。
func (s *identityStorage) loadPending() (*PendingIdentity, error) {
	metaBytes, err := os.ReadFile(s.path(filePendingName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取待签发隧道身份失败: %w", err)
	}
	var meta pendingMeta
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		return nil, fmt.Errorf("解析待签发隧道身份失败: %w", err)
	}
	if meta.ID == "" || meta.Hostname == "" || meta.CSR == "" {
		return nil, fmt.Errorf("待签发隧道身份文件不完整")
	}
	token, err := readTrimmed(s.path(fileTokenName))
	if err != nil {
		return nil, fmt.Errorf("读取隧道 token 失败: %w", err)
	}
	privateKey, err := os.ReadFile(s.path(filePrivateKeyName))
	if err != nil {
		return nil, fmt.Errorf("读取隧道私钥失败: %w", err)
	}
	return &PendingIdentity{
		ID:            meta.ID,
		Hostname:      meta.Hostname,
		Route:         meta.Route,
		Token:         token,
		CSR:           meta.CSR,
		PrivateKeyPEM: privateKey,
	}, nil
}

// savePending 保存证书申请中的中间身份。
func (s *identityStorage) savePending(p *PendingIdentity) error {
	if p == nil {
		return fmt.Errorf("保存待签发隧道身份失败: 身份为空")
	}
	if err := s.ensureDir(); err != nil {
		return err
	}
	meta := pendingMeta{
		ID:       p.ID,
		Hostname: p.Hostname,
		Route:    p.Route,
		CSR:      p.CSR,
	}
	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("编码待签发隧道身份失败: %w", err)
	}
	if err := writeFileAtomic(s.path(filePendingName), metaBytes, 0o600); err != nil {
		return err
	}
	if err := writeFileAtomic(s.path(fileTokenName), []byte(p.Token+"\n"), 0o600); err != nil {
		return err
	}
	return writeFileAtomic(s.path(filePrivateKeyName), p.PrivateKeyPEM, 0o600)
}

// removeAll 删除整个本地隧道身份目录（重置隧道时使用）。
func (s *identityStorage) removeAll() error {
	if s.dir == "" {
		return nil
	}
	if err := os.RemoveAll(s.dir); err != nil {
		return fmt.Errorf("删除隧道身份文件失败: %w", err)
	}
	return nil
}

func (s *identityStorage) ensureDir() error {
	if s.dir == "" {
		return fmt.Errorf("隧道身份目录为空")
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("创建隧道身份目录失败: %w", err)
	}
	// 目录权限尽量收紧为仅本用户可访问（Windows 上忽略失败）
	_ = os.Chmod(s.dir, 0o700)
	return nil
}

func readTrimmed(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// writeFileAtomic 写临时文件后重命名，避免半截文件；Unix 权限按 perm 设置（Windows 尽力而为）。
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建目录失败 %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(perm); err != nil && runtime.GOOS != "windows" {
		_ = tmp.Close()
		return fmt.Errorf("设置文件权限失败: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写入文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭临时文件失败: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("写入文件失败: %w", err)
	}
	cleanup = false
	return nil
}

// DefaultDataDir 返回默认的隧道身份目录：
//  1. 优先 oc-manager 便携状态目录 <exeDir>/agentdatas/state/tunnel（与其它状态数据一致）
//  2. 不可用时回退到系统用户配置目录（%AppData% / ~/.config / ~/Library/Application Support）
//  3. 再回退到用户缓存目录
func DefaultDataDir() string {
	var candidates []string
	if state := portable.StateHome(); state != "" {
		candidates = append(candidates, filepath.Join(state, "tunnel"))
	}
	if cfg, err := os.UserConfigDir(); err == nil && cfg != "" {
		candidates = append(candidates, filepath.Join(cfg, "oc-manager", "tunnel"))
	}
	if cache, err := os.UserCacheDir(); err == nil && cache != "" {
		candidates = append(candidates, filepath.Join(cache, "oc-manager", "tunnel"))
	}
	for _, dir := range candidates {
		if err := os.MkdirAll(dir, 0o700); err == nil {
			_ = os.Chmod(dir, 0o700)
			return dir
		}
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return filepath.Join(os.TempDir(), "oc-manager-tunnel")
}
