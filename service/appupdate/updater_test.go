package appupdate

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"oc-manager/model"
)

// TestPlatformAssetName 验证当前平台的资产文件名符合发布约定。
func TestPlatformAssetName(t *testing.T) {
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	// 用字面前缀（wantAssetPrefix）固定发布资产命名约定，而不是只看推导值
	if appAssetPrefix != wantAssetPrefix {
		t.Fatalf("appAssetPrefix = %q, want %q", appAssetPrefix, wantAssetPrefix)
	}
	want := fmt.Sprintf("%s-%s-%s%s", wantAssetPrefix, runtime.GOOS, runtime.GOARCH, ext)
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("当前平台不在支持列表")
	}
	got, err := platformAssetName()
	if err != nil {
		t.Fatalf("platformAssetName() error: %v", err)
	}
	if got != want {
		t.Errorf("platformAssetName() = %q, want %q", got, want)
	}
}

// TestParseAssetDigest 验证从 Release 详情 JSON 提取资产摘要。
func TestParseAssetDigest(t *testing.T) {
	hex := strings.Repeat("a", 64)
	body := []byte(`{"assets":[{"name":"other","digest":"sha256:` + strings.Repeat("b", 64) + `"},{"name":"asset.bin","digest":"SHA256:` + hex + `"}]}`)
	if got := parseAssetDigest(body, "asset.bin"); got != hex {
		t.Errorf("parseAssetDigest = %q, want %q", got, hex)
	}
	if got := parseAssetDigest(body, "missing"); got != "" {
		t.Errorf("missing asset should return empty, got %q", got)
	}
	if got := parseAssetDigest([]byte("not json"), "asset.bin"); got != "" {
		t.Errorf("invalid json should return empty, got %q", got)
	}
	if got := parseAssetDigest([]byte(`{"assets":[{"name":"x","digest":"md5:abc"}]}`), "x"); got != "" {
		t.Errorf("non-sha256 digest should return empty, got %q", got)
	}
}

// TestFileSHA256 验证文件摘要计算。
func TestFileSHA256(t *testing.T) {
	p := filepath.Join(t.TempDir(), "data.bin")
	if err := os.WriteFile(p, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%x", sha256.Sum256([]byte("hello")))
	got, err := fileSHA256(p)
	if err != nil {
		t.Fatalf("fileSHA256 error: %v", err)
	}
	if got != want {
		t.Errorf("fileSHA256 = %q, want %q", got, want)
	}
}

// TestWriteApplyScript 验证替换脚本生成：文件存在、包含等待旧进程/校验/回滚/启动关键步骤。
func TestWriteApplyScript(t *testing.T) {
	dir := t.TempDir()
	oldExe := filepath.Join(dir, "oc-manager")
	newExe := filepath.Join(dir, "oc-manager.new")
	bak := oldExe + ".bak"
	script, err := writeApplyScript(oldExe, newExe, bak, "2.1.5")
	if err != nil {
		t.Fatalf("writeApplyScript error: %v", err)
	}
	data, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	required := []string{"--version", "2.1.5", oldExe, newExe, bak}
	if runtime.GOOS == "windows" {
		required = append(required, "tasklist", "move /y", "start", ":rollback")
	} else {
		required = append(required, "kill -0", "mv -f", "nohup", "chmod +x")
	}
	for _, s := range required {
		if !strings.Contains(text, s) {
			t.Errorf("script missing %q", s)
		}
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(script)
		if err != nil || info.Mode()&0o111 == 0 {
			t.Errorf("unix script should be executable, mode=%v err=%v", info.Mode(), err)
		}
	}
}

// TestTaskTempName 验证不同下载任务的临时文件名互不相同（取消后重下同版本不互相覆盖）。
func TestTaskTempName(t *testing.T) {
	a := taskTempName(1)
	b := taskTempName(2)
	if a == b {
		t.Fatalf("taskTempName 不同代号应不同: %q", a)
	}
	if runtime.GOOS == "windows" && !strings.HasSuffix(a, ".exe") {
		t.Errorf("windows 临时文件应带 .exe 才能执行 --version 校验: %q", a)
	}
	if strings.ContainsAny(a, "/\\") {
		t.Errorf("临时文件名不应含路径分隔符: %q", a)
	}
}

// TestCheckLatestInvalidVersion 验证非法当前版本号时直接报错、不发起网络请求。
func TestCheckLatestInvalidVersion(t *testing.T) {
	res := CheckLatest("bad/version", model.ProxyConfig{})
	if res.Error == "" || res.IsLatest {
		t.Errorf("invalid version should error with isLatest=false, got %+v", res)
	}
}

// TestParseReleaseTagFromLocation 验证从 releases/latest 重定向地址解析版本 tag。
func TestParseReleaseTagFromLocation(t *testing.T) {
	cases := []struct {
		loc    string
		want   string
		wantOK bool
	}{
		{"https://github.com/Mrsandman327/OC-Manager/releases/tag/v1.9.6", "v1.9.6", true},
		{"https://www.github.com/Mrsandman327/OC-Manager/releases/tag/2.0.0-rc1", "2.0.0-rc1", true},
		{"/Mrsandman327/OC-Manager/releases/tag/v1.9.6", "v1.9.6", true},
		{"https://github.com/Mrsandman327/OC-Manager/releases/tag/v1.9.6/", "v1.9.6", true},
		{"https://evil.example.com/a/releases/tag/v1.9.6", "", false},
		{"https://github.com/Mrsandman327/OC-Manager/releases", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := parseReleaseTagFromLocation(c.loc)
		if ok != c.wantOK || got != c.want {
			t.Errorf("parseReleaseTagFromLocation(%q) = %q,%v want %q,%v", c.loc, got, ok, c.want, c.wantOK)
		}
	}
}

// TestFriendlyNetErr 验证网络错误归类为短句且不泄露完整 URL（含签名参数）。
func TestFriendlyNetErr(t *testing.T) {
	longURL := "https://release-assets.githubusercontent.com/xxx?token=secret-signature"
	timeoutErr := &url.Error{Op: "Get", URL: longURL, Err: context.DeadlineExceeded}
	msg := friendlyNetErr(timeoutErr, "下载")
	if strings.Contains(msg, "https://") || strings.Contains(msg, "secret-signature") {
		t.Errorf("错误提示不应泄露 URL: %q", msg)
	}
	if !strings.Contains(msg, "超时") {
		t.Errorf("超时错误应提示超时: %q", msg)
	}
	refused := &url.Error{Op: "Get", URL: longURL, Err: errors.New("dial tcp 127.0.0.1:7897: connectex: No connection could be made")}
	msg2 := friendlyNetErr(refused, "下载")
	if strings.Contains(msg2, "https://") || strings.Contains(msg2, "secret-signature") {
		t.Errorf("错误提示不应泄露 URL: %q", msg2)
	}
	if !strings.Contains(msg2, "代理") {
		t.Errorf("连接失败提示应引导检查代理: %q", msg2)
	}
}

// TestProbeFailMessage 验证版本校验失败提示：旧资产不支持 --version 时给出明确提示。
func TestProbeFailMessage(t *testing.T) {
	msg := probeFailMessage("1.9.6", "", errEmptyVersionOutput)
	if !strings.Contains(msg, "--version") || !strings.Contains(msg, "资产") {
		t.Errorf("不应把空输出当成版本不符: %q", msg)
	}
	if msgTimeout := probeFailMessage("1.9.6", "", errProbeTimeout); msgTimeout != msg {
		t.Errorf("超时应与空输出给出一致的资产提示: %q vs %q", msgTimeout, msg)
	}
	msg2 := probeFailMessage("1.9.6", "1.9.5", nil)
	if !strings.Contains(msg2, "1.9.6") || !strings.Contains(msg2, "1.9.5") {
		t.Errorf("版本不符应展示期望与实际版本: %q", msg2)
	}
}
