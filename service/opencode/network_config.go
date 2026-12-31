package opencode

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"oc-manager/internal/portable"
	"oc-manager/model"
)

// 网络配置持久化：每个节点的 OC Manager 在自身配置目录保存完整网络配置
// （serviceHost/servicePort/servicePassword/proxyEnabled/proxyHost/proxyPort/noProxy/userEnv）。
// 远端工作区通过 WorkspaceCall 调用 GetNetworkConfig/SaveNetworkConfig 读写对应节点的这份配置；
// 启动/更新 OpenCode 时后端优先读取这份配置，避免依赖不完整的 service.json。

const networkConfigFileName = "network-config.json"

// networkConfigMu 串行化网络配置文件的读写，避免并发保存/读取交错。
var networkConfigMu sync.Mutex

// defaultServiceNetworkConfig 返回网络配置默认值（与前端 config.js 默认值保持一致）。
func defaultServiceNetworkConfig() model.ServiceNetworkConfig {
	return model.ServiceNetworkConfig{
		ServiceHost:     "127.0.0.1",
		ServicePort:     "49374",
		ServicePassword: "12345678",
		ProxyEnabled:    false,
		ProxyHost:       "127.0.0.1",
		ProxyPort:       "7897",
		NoProxy:         "",
		UserEnv:         []model.EnvKV{},
	}
}

// normalizeServiceNetworkConfig 规范化外部输入：补齐默认值、校验端口、清理空环境变量项。
func normalizeServiceNetworkConfig(raw model.ServiceNetworkConfig) model.ServiceNetworkConfig {
	def := defaultServiceNetworkConfig()
	cfg := raw

	cfg.ServiceHost = strings.TrimSpace(cfg.ServiceHost)
	if cfg.ServiceHost == "" {
		cfg.ServiceHost = def.ServiceHost
	}

	port := strings.TrimSpace(cfg.ServicePort)
	if port == "0" {
		port = ""
	}
	if n, err := strconv.Atoi(port); err != nil || n <= 0 || n > 65535 {
		cfg.ServicePort = def.ServicePort
	} else {
		cfg.ServicePort = strconv.Itoa(n)
	}

	cfg.ServicePassword = strings.TrimSpace(cfg.ServicePassword)
	if cfg.ServicePassword == "" {
		cfg.ServicePassword = def.ServicePassword
	}

	cfg.ProxyHost = strings.TrimSpace(cfg.ProxyHost)
	if cfg.ProxyHost == "" {
		cfg.ProxyHost = def.ProxyHost
	}

	proxyPort := strings.TrimSpace(cfg.ProxyPort)
	if n, err := strconv.Atoi(proxyPort); err != nil || n <= 0 || n > 65535 {
		cfg.ProxyPort = def.ProxyPort
	} else {
		cfg.ProxyPort = strconv.Itoa(n)
	}

	cfg.NoProxy = strings.TrimSpace(cfg.NoProxy)
	env := make([]model.EnvKV, 0, len(cfg.UserEnv))
	for _, kv := range cfg.UserEnv {
		key := strings.TrimSpace(kv.Key)
		if key == "" {
			continue
		}
		env = append(env, model.EnvKV{Key: key, Value: kv.Value})
	}
	cfg.UserEnv = env
	return cfg
}

// defaultConfigDir 返回 OC Manager 节点配置目录，直接复用 portable.ConfigDir()，
// 与 workspace 等模块共用同一目录规则，避免两边漂移。
func defaultConfigDir() string {
	return portable.ConfigDir()
}

// networkConfigFilePath 返回网络配置文件路径。
func networkConfigFilePath() string {
	return filepath.Join(defaultConfigDir(), networkConfigFileName)
}

// loadNetworkConfigFrom 从指定路径读取网络配置；文件不存在或损坏时返回默认配置与 false。
func loadNetworkConfigFrom(path string) (model.ServiceNetworkConfig, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return defaultServiceNetworkConfig(), false
	}
	var cfg model.ServiceNetworkConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		// 文件存在但 JSON 损坏：按未初始化处理，不做额外备份；
		// 后续保存通过临时文件 + 原子重命名直接替换该损坏文件。
		return defaultServiceNetworkConfig(), false
	}
	return normalizeServiceNetworkConfig(cfg), true
}

// renameFileWithRetry 覆盖重命名文件；Windows 上目标文件可能被杀毒/索引等短暂占用，
// 失败时进行短时间重试，仍失败则返回最后一次错误。
func renameFileWithRetry(src, dst string) error {
	var err error
	for i := 0; i < 4; i++ {
		err = os.Rename(src, dst)
		if err == nil {
			return nil
		}
		time.Sleep(time.Duration(i+1) * 30 * time.Millisecond)
	}
	return err
}

// saveNetworkConfigTo 原子写入网络配置文件（目录 0700、文件 0600，先写临时文件再重命名）。
func saveNetworkConfigTo(path string, cfg model.ServiceNetworkConfig) error {
	cfg = normalizeServiceNetworkConfig(cfg)
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建网络配置目录失败: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".network-config-*.tmp")
	if err != nil {
		return fmt.Errorf("写入网络配置失败: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写入网络配置失败: %w", err)
	}
	_ = tmp.Chmod(0o600)
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("写入网络配置失败: %w", err)
	}
	if err := renameFileWithRetry(tmpName, path); err != nil {
		return fmt.Errorf("写入网络配置失败（配置文件可能被其他进程占用，请重试）: %w", err)
	}
	// Windows 上 Chmod 可能不生效，尽力而为；Unix 下确保权限为 0600。
	_ = os.Chmod(path, 0o600)
	return nil
}

// LoadServiceNetworkConfig 读取本机保存的完整网络配置；
// 返回配置与是否存在已保存文件（不存在时返回默认配置与 false）。
func LoadServiceNetworkConfig() (model.ServiceNetworkConfig, bool) {
	networkConfigMu.Lock()
	defer networkConfigMu.Unlock()
	return loadNetworkConfigFrom(networkConfigFilePath())
}

// GetServiceNetworkConfigState 返回网络配置读取结果（供前端显示与首次迁移判断）。
func GetServiceNetworkConfigState() model.ServiceNetworkConfigState {
	cfg, ok := LoadServiceNetworkConfig()
	return model.ServiceNetworkConfigState{Initialized: ok, Config: cfg}
}

// SaveServiceNetworkConfig 校验并保存网络配置到本机配置文件，成功后广播配置变更事件，
// 使本机其他界面以及通过远端工作区连接进来的客户端刷新显示。
func SaveServiceNetworkConfig(raw model.ServiceNetworkConfig) (model.ServiceNetworkConfigState, error) {
	cfg := normalizeServiceNetworkConfig(raw)
	networkConfigMu.Lock()
	err := saveNetworkConfigTo(networkConfigFilePath(), cfg)
	networkConfigMu.Unlock()
	if err != nil {
		return model.ServiceNetworkConfigState{}, err
	}
	state := model.ServiceNetworkConfigState{Initialized: true, Config: cfg}
	// 事件只用于通知界面刷新缓存；不下发含明文口令的完整配置，避免扩大暴露面
	BroadcastFrontendEvent("oc-network-config-changed", `{"initialized":true}`)
	return state, nil
}

// ResolveProxyConfig 返回实际使用的代理配置：调用方未提供（零值）时回退到节点保存的
// 完整网络配置中的代理；否则使用调用方显式传入的代理（包括显式禁用）。
func ResolveProxyConfig(proxy model.ProxyConfig) model.ProxyConfig {
	if isZeroProxyConfig(proxy) {
		if cfg, ok := LoadServiceNetworkConfig(); ok {
			return cfg.ProxyConfig()
		}
	}
	return proxy
}

// isZeroProxyConfig 判断代理配置是否等同于“未提供”（用于启动/下载时回退到本机保存的完整配置）。
func isZeroProxyConfig(proxy model.ProxyConfig) bool {
	return !proxy.ProxyEnabled &&
		strings.TrimSpace(proxy.ProxyHost) == "" &&
		strings.TrimSpace(proxy.ProxyPort) == "" &&
		strings.TrimSpace(proxy.NoProxy) == "" &&
		len(proxy.UserEnv) == 0
}
