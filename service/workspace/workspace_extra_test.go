package workspace

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"oc-manager/model"
)

// TestIsSelfAddressVariants 验证本机 Web 服务地址的规范化比较（大小写、末尾斜杠、默认端口、IPv6）。
func TestIsSelfAddressVariants(t *testing.T) {
	self := []string{
		"http://127.0.0.1:8081",
		"http://localhost:8081",
		"http://[::1]:8081",
		"http://0.0.0.0:8081",
		"https://self.example.com",
		"http://192.168.1.5:8081",
	}
	m := NewManager(Options{
		StoreDir:      t.TempDir(),
		SelfAddresses: func() []string { return self },
	})
	t.Cleanup(m.Close)
	cases := map[string]bool{
		"http://127.0.0.1:8081":        true,
		"http://127.0.0.1:8081/":       true,
		"http://localhost.:8081":       true, // 主机名尾点规范化后与本机 localhost 相同
		"https://SELF.example.com/":    true, // 忽略协议与大小写，默认端口按 443 归一
		"https://self.example.com:443": true,
		"http://[::1]:8081":            true,
		"http://0.0.0.0:8081":          true,
		"http://192.168.1.5:8081":      true,
		"http://127.0.0.2:8081":        true,  // 同端口的回环别名仍属于本机 Web 服务
		"http://127.0.0.2:8082":        false, // 其它端口（另一套 OC Manager）允许
		"http://127.0.0.1:8082":        false, // 其它端口（另一套 OC Manager）允许
		"https://other.example.com":    false,
		"http://192.168.1.5:8082":      false,
	}
	for raw, want := range cases {
		norm, err := normalizeRemoteURL(raw)
		if err != nil {
			t.Fatalf("normalizeRemoteURL(%q) 失败: %v", raw, err)
		}
		if got := m.isSelfAddress(norm); got != want {
			t.Fatalf("isSelfAddress(%q) = %v，期望 %v", raw, got, want)
		}
	}
}

// TestManagerLifecycleSaveFailureKeepsState 验证写盘失败时 Update/Login/Remove 不修改内存状态、
// 不停止节点事件循环（避免出现「删除失败但列表已消失」或配置与磁盘不一致）。
func TestManagerLifecycleSaveFailureKeepsState(t *testing.T) {
	fr := newFakeRemote(t, "secret-pass")
	ctx := context.Background()
	m := NewManager(Options{StoreDir: t.TempDir()})
	m.Start(ctx)
	t.Cleanup(m.Close)

	info, err := m.Add(ctx, model.RemoteWorkspaceInput{Name: "远程", URL: fr.srv.URL, Password: "secret-pass"})
	if err != nil {
		t.Fatalf("Add 失败: %v", err)
	}

	// 让配置写入失败：把 StoreDir 指向一个普通文件路径（MkdirAll 会报错）
	badDir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(badDir, []byte("x"), 0o600); err != nil {
		t.Fatalf("准备坏目录失败: %v", err)
	}
	m.mu.Lock()
	m.store = NewStore(badDir)
	m.mu.Unlock()

	if _, err := m.Update(ctx, info.ID, model.RemoteWorkspaceInput{Name: "改名", URL: fr.srv.URL}); err == nil {
		t.Fatal("写盘失败时 Update 应返回错误")
	}
	if _, err := m.Login(ctx, info.ID, "secret-pass"); err == nil {
		t.Fatal("写盘失败时 Login 应返回错误")
	}
	if err := m.Remove(info.ID); err == nil {
		t.Fatal("写盘失败时 Remove 应返回错误")
	}

	n := m.getNode(info.ID)
	if n == nil {
		t.Fatal("Remove 写盘失败后节点不应从内存消失")
	}
	n.mu.Lock()
	cfg := n.cfg
	status := n.status
	n.mu.Unlock()
	if cfg.Name != "远程" || cfg.Password != "secret-pass" || cfg.URL != fr.srv.URL {
		t.Fatalf("写盘失败后内存配置不应变化: %+v", cfg)
	}
	// runNode 是异步启动的，等待回到在线状态后再断言（避免读到短暂的 connecting）
	waitNodeStatus(t, m, info.ID, StatusOnline)
	n.mu.Lock()
	status = n.status
	n.mu.Unlock()
	if status != StatusOnline {
		t.Fatalf("写盘失败后节点事件循环应保持在线，实际状态 %q", status)
	}
	if _, err := m.Call(ctx, info.ID, "Echo", []json.RawMessage{json.RawMessage(`"ok"`)}); err != nil {
		t.Fatalf("写盘失败后节点应仍可调用: %v", err)
	}
	if list := m.List(); len(list) != 2 {
		t.Fatalf("Remove 写盘失败后列表应仍保留节点，实际 %+v", list)
	}
}

// TestWorkspaceInfoDoesNotExposePassword 验证对外列表 JSON 中不包含远端访问密码。
func TestWorkspaceInfoDoesNotExposePassword(t *testing.T) {
	fr := newFakeRemote(t, "very-secret-password")
	ctx := context.Background()
	m := NewManager(Options{StoreDir: t.TempDir()})
	m.Start(ctx)
	t.Cleanup(m.Close)
	if _, err := m.Add(ctx, model.RemoteWorkspaceInput{Name: "远程", URL: fr.srv.URL, Password: "very-secret-password"}); err != nil {
		t.Fatalf("Add 失败: %v", err)
	}
	data, err := json.Marshal(m.List())
	if err != nil {
		t.Fatalf("序列化列表失败: %v", err)
	}
	text := string(data)
	if strings.Contains(text, "very-secret-password") || strings.Contains(text, `"password"`) {
		t.Fatalf("工作区列表 JSON 不应包含密码字段: %s", text)
	}
}
