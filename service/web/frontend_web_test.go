package web

import (
	"compress/gzip"
	"io"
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
