package web

import (
	"compress/gzip"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

// TestStaticGzipAndCacheHeaders 验证静态资源 gzip 压缩与缓存头。
func TestStaticGzipAndCacheHeaders(t *testing.T) {
	fsys := fstest.MapFS{
		"index.html":    &fstest.MapFile{Data: []byte("<html>index</html>")},
		"assets/app.js": &fstest.MapFile{Data: []byte(strings.Repeat("console.log('hello');\n", 20))},
	}
	handler := newFrontendWebHandler(fsys, stubWebBridge{})

	// 1. gzip 请求 index.html：Content-Encoding gzip、可正常解压、Cache-Control no-cache
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("index 状态码 = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("index Content-Encoding = %q，期望 gzip", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("index Cache-Control = %q，期望 no-cache", got)
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("缺少 Vary: Accept-Encoding，实际 %q", rec.Header().Get("Vary"))
	}
	gz, err := gzip.NewReader(strings.NewReader(rec.Body.String()))
	if err != nil {
		t.Fatalf("gzip 解压失败: %v", err)
	}
	body, err := io.ReadAll(gz)
	_ = gz.Close()
	if err != nil || string(body) != "<html>index</html>" {
		t.Fatalf("解压后的 index 内容异常: %q, %v", string(body), err)
	}

	// 2. 其它静态资源：Cache-Control 1 小时，同样 gzip
	req = httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("app.js 状态码 = %d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=600" {
		t.Fatalf("app.js Cache-Control = %q", got)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("app.js Content-Encoding = %q，期望 gzip", got)
	}

	// 3. 未声明 gzip 的客户端不压缩
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("未声明 Accept-Encoding: gzip 时不应压缩，实际 %q", rec.Header().Get("Content-Encoding"))
	}
	if got := rec.Body.String(); got != "<html>index</html>" {
		t.Fatalf("未压缩内容异常: %q", got)
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("未压缩响应也应带 Vary: Accept-Encoding，实际 %q", rec.Header().Get("Vary"))
	}

	// 4. 404 响应不缓存
	req = httptest.NewRequest(http.MethodGet, "/assets/missing.js", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing 状态码 = %d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "" {
		t.Fatalf("404 响应不应设置 Cache-Control，实际 %q", got)
	}
}

// TestIsWildcardListenHost 验证通配监听地址判定。
func TestIsWildcardListenHost(t *testing.T) {
	cases := map[string]bool{
		"":            true,
		"0.0.0.0":     true,
		" 0.0.0.0 ":   true,
		"::":          true,
		"[::]":        true,
		"127.0.0.1":   false,
		"192.168.1.2": false,
		"localhost":   false,
	}
	for host, want := range cases {
		if got := isWildcardListenHost(host); got != want {
			t.Errorf("isWildcardListenHost(%q) = %v, want %v", host, got, want)
		}
	}
}

// TestFrontendWebAccessURL 验证访问 URL 构造：非通配地址原样保留；通配地址显示可用 IP（不显示 0.0.0.0）。
func TestFrontendWebAccessURL(t *testing.T) {
	if got := frontendWebAccessURL("192.168.1.10", 8081); got != "http://192.168.1.10:8081" {
		t.Errorf("具体 IP 应原样展示: %q", got)
	}
	if got := frontendWebAccessURL("127.0.0.1", 9000); got != "http://127.0.0.1:9000" {
		t.Errorf("回环地址应原样展示: %q", got)
	}
	for _, host := range []string{"0.0.0.0", "::", "[::]", ""} {
		u := frontendWebAccessURL(host, 8081)
		if !strings.HasPrefix(u, "http://") || !strings.HasSuffix(u, ":8081") {
			t.Errorf("通配地址 %q 的 URL 格式异常: %q", host, u)
			continue
		}
		rest := strings.TrimPrefix(u, "http://")
		displayHost := rest[:strings.LastIndex(rest, ":")]
		if displayHost == "" || displayHost == "0.0.0.0" || displayHost == "::" || displayHost == "[::]" {
			t.Errorf("通配地址 %q 不应展示通配 host: %q", host, u)
		}
	}
	// IPv6 字面量需补方括号；已带方括号的不重复补
	if got := frontendWebAccessURL("::1", 8081); got != "http://[::1]:8081" {
		t.Errorf("IPv6 回环应补方括号: %q", got)
	}
	if got := frontendWebAccessURL("[::1]", 8081); got != "http://[::1]:8081" {
		t.Errorf("带方括号的 IPv6 不应重复加括号: %q", got)
	}
	if got := frontendWebAccessURL("fe80::1", 9000); got != "http://[fe80::1]:9000" {
		t.Errorf("IPv6 地址应补方括号: %q", got)
	}
}

// nonLocalTestIP 选一个确定不属于本机网卡地址的测试 IP（避免测试机恰有 203.0.113.1 时误失败）。
func nonLocalTestIP(t *testing.T) string {
	t.Helper()
	for _, cand := range []string{"203.0.113.1", "198.51.100.1", "192.0.2.1"} {
		ip := net.ParseIP(cand)
		if ip != nil && !isLocalInterfaceIP(ip) {
			return cand
		}
	}
	t.Skip("本机网卡包含所有候选测试 IP，跳过非本机 IP 用例")
	return ""
}

// TestValidateFrontendListenHost 验证监听地址探测：通配/回环/localhost 可用；非本机 IP 报错。
func TestValidateFrontendListenHost(t *testing.T) {
	for _, host := range []string{"", "0.0.0.0", "::", "[::]", "127.0.0.1", "[127.0.0.1]", "localhost", "::1", "[::1]"} {
		if err := validateFrontendListenHost(host); err != nil {
			t.Errorf("validateFrontendListenHost(%q) 应可用，got %v", host, err)
		}
	}
	nonLocal := nonLocalTestIP(t)
	if err := validateFrontendListenHost(nonLocal); err == nil {
		t.Errorf("非本机 IP %s 应判定不可用", nonLocal)
	}
	// 主机名等非 IP 字面量交给 net.Listen 处理
	if err := validateFrontendListenHost("example.invalid"); err != nil {
		t.Errorf("主机名不应在校验阶段报错: %v", err)
	}
}

// TestStartFrontendWebServerRejectsNonLocalHost 验证启动前探测：非本机 IP 直接报错且不启动服务。
func TestStartFrontendWebServerRejectsNonLocalHost(t *testing.T) {
	if FrontendWebRunning() {
		t.Skip("已有页面 Web 服务在运行")
	}
	nonLocal := nonLocalTestIP(t)
	fsys := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<html></html>")}}
	res := StartFrontendWebServer(fsys, stubWebBridge{}, 0, nonLocal, "")
	if res.Running || res.Error == "" || !strings.Contains(res.Error, "不是本机 IP") {
		t.Fatalf("非本机 IP %s 应由启动前探测拒绝，got %+v", nonLocal, res)
	}
}
