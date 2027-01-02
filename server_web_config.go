//go:build server

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"oc-manager/internal/portable"
)

// 服务版 Web 参数默认值。
// 配置文件：<exeDir>/config/web-server.json（OC Manager 自身配置，不放进 opencode 数据目录 agentdatas）
const (
	defaultServerWebHost        = "0.0.0.0"
	defaultServerWebPort        = 8081
	defaultServerRemoteAccess   = true
	serverWebConfigFileName     = "web-server.json"
)

// serverWebConfig 是 web-server.json 的规范化结果（缺失字段已补默认值）。
// 命令行显式传入的参数会覆盖对应字段，并在生效后写回文件。
type serverWebConfig struct {
	Host         string `json:"host"`
	Port         int    `json:"port"`
	Password     string `json:"password"`
	RemoteAccess bool   `json:"remoteAccess"`
}

// serverWebConfigRaw 是文件反序列化用的中间结构：
// 用指针区分「字段缺失」（沿用默认值）与「显式写了 false / 0 / 空串」。
type serverWebConfigRaw struct {
	Host         string `json:"host"`
	Port         int    `json:"port"`
	Password     string `json:"password"`
	RemoteAccess *bool  `json:"remoteAccess"`
}

// serverWebConfigPath 返回服务版 Web 配置文件路径：<exeDir>/config/web-server.json。
// 不放进 agentdatas：那里是 opencode 的配置/数据目录，Web 服务参数属于 OC Manager 自身。
func serverWebConfigPath() string {
	dir := portable.ExeDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "config", serverWebConfigFileName)
}

// loadServerWebConfig 读取配置文件并补齐默认值。
// 返回 (规范化配置, 文件是否存在, 错误)。文件不存在不算错误，exists=false 时配置为默认值。
func loadServerWebConfig(path string) (serverWebConfig, bool, error) {
	def := serverWebConfig{
		Host:         defaultServerWebHost,
		Port:         defaultServerWebPort,
		Password:     "",
		RemoteAccess: defaultServerRemoteAccess,
	}
	if path == "" {
		return def, false, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return def, false, nil
		}
		return def, false, fmt.Errorf("读取配置文件 %s 失败: %w", path, err)
	}
	var raw serverWebConfigRaw
	if err := json.Unmarshal(data, &raw); err != nil {
		return def, true, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
	}
	cfg := def
	if h := strings.TrimSpace(raw.Host); h != "" {
		cfg.Host = h
	}
	if raw.Port != 0 {
		if raw.Port < 0 || raw.Port > 65535 {
			return def, true, fmt.Errorf("配置文件 %s 端口无效: %d（有效范围 1-65535）", path, raw.Port)
		}
		cfg.Port = raw.Port
	}
	if raw.Password != "" {
		cfg.Password = raw.Password
	}
	if raw.RemoteAccess != nil {
		cfg.RemoteAccess = *raw.RemoteAccess
	}
	return cfg, true, nil
}

// saveServerWebConfig 将生效配置写入文件（目录不存在时自动创建）。
// 先写同目录临时文件（CreateTemp 默认 0600，Unix 下即收紧权限），
// 再 os.Rename 原子替换：避免写到一半进程被杀留下半截 JSON 导致下次启动解析失败。
func saveServerWebConfig(path string, cfg serverWebConfig) error {
	if path == "" {
		return errors.New("无法确定配置文件路径")
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, serverWebConfigFileName+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
