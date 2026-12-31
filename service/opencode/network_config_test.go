package opencode

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"oc-manager/model"
)

// TestServiceNetworkConfigRoundTrip 验证完整网络配置（含代理与环境变量）能正确规范化并原子读写。
func TestServiceNetworkConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "network-config.json")
	in := model.ServiceNetworkConfig{
		ServiceHost:     "0.0.0.0",
		ServicePort:     "51234",
		ServicePassword: "secret",
		ProxyEnabled:    true,
		ProxyHost:       "10.0.0.2",
		ProxyPort:       "8080",
		NoProxy:         "example.local",
		UserEnv: []model.EnvKV{
			{Key: "FOO", Value: "bar"},
			{Key: "  ", Value: "ignored"},
		},
	}
	if err := saveNetworkConfigTo(path, in); err != nil {
		t.Fatalf("saveNetworkConfigTo: %v", err)
	}
	// Unix 下校验文件权限为 0600（Windows 下 Chmod 不生效，不做断言）
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(path); err == nil && fi.Mode().Perm()&0o077 != 0 {
			t.Fatalf("file permission too open: %o", fi.Mode().Perm())
		}
	}
	got, ok := loadNetworkConfigFrom(path)
	if !ok {
		t.Fatalf("expected initialized config")
	}
	if got.ServiceHost != "0.0.0.0" || got.ServicePort != "51234" || got.ServicePassword != "secret" {
		t.Fatalf("service fields mismatch: %+v", got)
	}
	if !got.ProxyEnabled || got.ProxyHost != "10.0.0.2" || got.ProxyPort != "8080" || got.NoProxy != "example.local" {
		t.Fatalf("proxy fields mismatch: %+v", got)
	}
	if len(got.UserEnv) != 1 || got.UserEnv[0].Key != "FOO" || got.UserEnv[0].Value != "bar" {
		t.Fatalf("userEnv mismatch: %+v", got.UserEnv)
	}
	proxy := got.ProxyConfig()
	if !proxy.ProxyEnabled || proxy.ProxyHost != "10.0.0.2" || len(proxy.UserEnv) != 1 {
		t.Fatalf("ProxyConfig conversion mismatch: %+v", proxy)
	}
}

// TestServiceNetworkConfigDefaultsAndNormalize 验证缺失文件返回默认值且非法端口/空密码被规范化。
func TestServiceNetworkConfigDefaultsAndNormalize(t *testing.T) {
	dir := t.TempDir()
	_, ok := loadNetworkConfigFrom(filepath.Join(dir, "missing.json"))
	if ok {
		t.Fatalf("missing file should not be initialized")
	}
	cfg := normalizeServiceNetworkConfig(model.ServiceNetworkConfig{
		ServiceHost: "",
		ServicePort: "0",
		ProxyPort:   "99999",
	})
	def := defaultServiceNetworkConfig()
	if cfg.ServiceHost != def.ServiceHost || cfg.ServicePort != def.ServicePort || cfg.ServicePassword != def.ServicePassword {
		t.Fatalf("defaults mismatch: %+v", cfg)
	}
	if cfg.ProxyHost != def.ProxyHost || cfg.ProxyPort != def.ProxyPort {
		t.Fatalf("proxy defaults mismatch: %+v", cfg)
	}
}

// TestIsZeroProxyConfig 验证“空代理”判定：空对象为 true，显式配置为 false。
func TestIsZeroProxyConfig(t *testing.T) {
	if !isZeroProxyConfig(model.ProxyConfig{}) {
		t.Fatalf("empty proxy should be zero")
	}
	if isZeroProxyConfig(model.ProxyConfig{ProxyEnabled: true}) {
		t.Fatalf("enabled proxy should not be zero")
	}
	if isZeroProxyConfig(model.ProxyConfig{ProxyHost: "127.0.0.1"}) {
		t.Fatalf("proxy host set should not be zero")
	}
}

// TestIsZeroProxyConfigExplicitDisable 验证旧版前端显式传“关闭代理 + 默认地址端口”时
// 不会被当作未提供代理而误回退到已保存的启用代理配置。
func TestIsZeroProxyConfigExplicitDisable(t *testing.T) {
	p := model.ProxyConfig{
		ProxyEnabled: false,
		ProxyHost:    "127.0.0.1",
		ProxyPort:    "7897",
	}
	if isZeroProxyConfig(p) {
		t.Fatalf("explicit disabled proxy with defaults must not be treated as zero")
	}
}

// TestLoadNetworkConfigCorruptReplacedOnSave 验证损坏的网络配置文件按未初始化处理，
// 且后续保存会直接用新配置替换损坏文件（不生成 .corrupt 备份）。
func TestLoadNetworkConfigCorruptReplacedOnSave(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "network-config.json")
	if err := os.WriteFile(path, []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	if _, ok := loadNetworkConfigFrom(path); ok {
		t.Fatalf("corrupt file should not be treated as initialized")
	}
	// 损坏文件保持原位，等待后续保存替换
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("corrupt file should remain until replaced: %v", err)
	}
	cfg := model.ServiceNetworkConfig{ServiceHost: "127.0.0.1", ServicePort: "49375", ServicePassword: "pwd"}
	if err := saveNetworkConfigTo(path, cfg); err != nil {
		t.Fatalf("saveNetworkConfigTo: %v", err)
	}
	got, ok := loadNetworkConfigFrom(path)
	if !ok || got.ServicePort != "49375" || got.ServicePassword != "pwd" {
		t.Fatalf("saved config should replace corrupt file, got ok=%v cfg=%+v", ok, got)
	}
	if _, err := os.Stat(path + ".corrupt"); !os.IsNotExist(err) {
		t.Fatalf("should not create .corrupt backup, stat err=%v", err)
	}
}
