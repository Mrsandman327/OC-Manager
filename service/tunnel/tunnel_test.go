package tunnel

import (
	"bytes"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// ---- 对齐 opentunnel spec/vectors 的用例 ----

func TestRouteForSNI(t *testing.T) {
	cases := []struct {
		hostname string
		sni      string
		want     string
	}{
		{"demo.opentunnel.xyz", "demo.opentunnel.xyz", "@"},
		{"demo.opentunnel.xyz", "api.demo.opentunnel.xyz", "api"},
		{"demo.opentunnel.xyz", "API.Demo.OpenTunnel.xyz", "api"},
		{"demo.opentunnel.xyz", "a.b.demo.opentunnel.xyz", ""},
		{"demo.opentunnel.xyz", "other.opentunnel.xyz", ""},
		{"demo.opentunnel.xyz", "xdemo.opentunnel.xyz", ""},
		{"demo.opentunnel.xyz", ".demo.opentunnel.xyz", ""},
		{"demo.opentunnel.xyz", "", ""},
	}
	for _, tc := range cases {
		if got := RouteForSNI(tc.sni, tc.hostname); got != tc.want {
			t.Errorf("RouteForSNI(%q, %q) = %q，期望 %q", tc.sni, tc.hostname, got, tc.want)
		}
	}
}

func TestIsValidRoute(t *testing.T) {
	cases := []struct {
		value string
		valid bool
	}{
		{"@", true},
		{"api", true},
		{"a", true},
		{"my-app2", true},
		{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", true},
		{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", false},
		{"-api", false},
		{"api-", false},
		{"Api", false},
		{"a.b", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsValidRoute(tc.value); got != tc.valid {
			t.Errorf("IsValidRoute(%q) = %v，期望 %v", tc.value, got, tc.valid)
		}
	}
}

func TestParseTarget(t *testing.T) {
	valid := map[string]Target{
		"127.0.0.1:3000": {Host: "127.0.0.1", Port: 3000},
		"localhost:8080": {Host: "localhost", Port: 8080},
		"[::1]:4000":     {Host: "::1", Port: 4000},
	}
	for value, want := range valid {
		got, err := ParseTarget(value)
		if err != nil {
			t.Errorf("ParseTarget(%q) 返回错误: %v", value, err)
			continue
		}
		if got != want {
			t.Errorf("ParseTarget(%q) = %+v，期望 %+v", value, got, want)
		}
	}
	invalid := []string{
		"127.0.0.1", "http://127.0.0.1:3000", "127.0.0.1:0", "127.0.0.1:65536",
		":3000", "127.0.0.1:3000/path", "[::1:4000",
	}
	for _, value := range invalid {
		if got, err := ParseTarget(value); err == nil {
			t.Errorf("ParseTarget(%q) 应报错，实际得到 %+v", value, got)
		}
	}
}

func TestDataFrameVectors(t *testing.T) {
	cases := []struct {
		conn    uint32
		payload string // hex
		frame   string // hex
	}{
		{0, "", "00000000"},
		{1, "68656c6c6f", "0000000168656c6c6f"},
		{4294967295, "ff00", "ffffffffff00"},
		{305419896, "16030100", "1234567816030100"},
	}
	for _, tc := range cases {
		payload, _ := hex.DecodeString(tc.payload)
		wantFrame, _ := hex.DecodeString(tc.frame)
		frame := buildDataFrame(tc.conn, payload)
		if !bytes.Equal(frame, wantFrame) {
			t.Errorf("buildDataFrame(%d, %s) = %s，期望 %s", tc.conn, tc.payload, hex.EncodeToString(frame), tc.frame)
		}
		conn, gotPayload, ok := parseDataFrame(wantFrame)
		if !ok || conn != tc.conn || !bytes.Equal(gotPayload, payload) {
			t.Errorf("parseDataFrame(%s) = (%d, %s, %v)，期望 (%d, %s, true)",
				tc.frame, conn, hex.EncodeToString(gotPayload), ok, tc.conn, tc.payload)
		}
	}
	if _, _, ok := parseDataFrame([]byte{1, 2, 3}); ok {
		t.Error("不足 4 字节的帧应解析失败")
	}
}

func TestParseServerControl(t *testing.T) {
	valid := []string{
		`{"type":"attached","session":"sess_1","routes":["api"],"heartbeat_ms":15000,"idle_timeout_ms":45000}`,
		`{"type":"attach_error","code":"bad_token"}`,
		`{"type":"open","conn":1,"peer":"203.0.113.9","sni":"api.demo.opentunnel.xyz","alpn":"h2,http/1.1"}`,
		`{"type":"ping","time_sent":1700000000000}`,
		`{"type":"pong","time_sent":1700000000000}`,
		`{"type":"drain","reason":"deploy"}`,
		`{"type":"end","conn":1}`,
		`{"type":"reset","conn":1,"code":"client_io_error"}`,
		`{"type":"attached","session":"s","routes":[],"heartbeat_ms":1,"idle_timeout_ms":2,"future_field":true}`,
	}
	for _, text := range valid {
		if _, ok := parseServerControl(text); !ok {
			t.Errorf("合法控制消息解析失败: %s", text)
		}
	}
	invalid := []string{
		`{"type":"open","conn":-1,"peer":"x","sni":"x","alpn":""}`,
		`{"type":"open","conn":4294967296,"peer":"x","sni":"x","alpn":""}`,
		`{"type":"end"}`,
		`{"type":"attached","session":"s"}`,
		`{"conn":1}`,
		`{"type":"future_message","anything":true}`,
		`not json`,
		`[]`,
	}
	for _, text := range invalid {
		if msg, ok := parseServerControl(text); ok {
			t.Errorf("非法/未知控制消息应被忽略，实际解析为 %+v: %s", msg, text)
		}
	}

	msg, ok := parseServerControl(`{"type":"open","conn":7,"peer":"p","sni":"api.demo.opentunnel.xyz","alpn":"http/1.1"}`)
	if !ok || msg.Type != "open" || msg.Conn != 7 || msg.SNI != "api.demo.opentunnel.xyz" || msg.Peer != "p" {
		t.Errorf("open 消息解析结果异常: %+v ok=%v", msg, ok)
	}
}

func TestRetryableStatus(t *testing.T) {
	type row struct {
		status int
		idem   bool // 幂等请求是否重试
		create bool // 创建/删除请求是否重试
	}
	rows := []row{
		{200, false, false}, {400, false, false}, {401, false, false}, {404, false, false},
		{409, false, false}, {429, true, true},
		{500, true, false}, {502, true, false}, {503, true, true}, {504, true, false},
		{520, true, false}, {521, true, true}, {522, true, true}, {523, true, true},
		{524, true, false}, {525, true, true}, {526, true, false}, {527, true, false},
	}
	for _, r := range rows {
		if got := retryableStatus(r.status, retryIdempotent); got != r.idem {
			t.Errorf("retryableStatus(%d, idempotent) = %v，期望 %v", r.status, got, r.idem)
		}
		if got := retryableStatus(r.status, retryCreateDelete); got != r.create {
			t.Errorf("retryableStatus(%d, createDelete) = %v，期望 %v", r.status, got, r.create)
		}
	}
}

func TestRetryDelay(t *testing.T) {
	// Retry-After 优先，最多 8 秒
	if got := retryDelay(0, "3"); got != 3*time.Second {
		t.Errorf("retryDelay(0, \"3\") = %v，期望 3s", got)
	}
	if got := retryDelay(2, "120"); got != 8*time.Second {
		t.Errorf("retryDelay(2, \"120\") = %v，期望上限 8s", got)
	}
	// 非数字 Retry-After 回退普通退避；检查各 attempt 的范围
	type bounds struct {
		attempt int
		retry   string
		min     time.Duration
		max     time.Duration
	}
	cases := []bounds{
		{0, "", 125 * time.Millisecond, 250 * time.Millisecond},
		{1, "", 250 * time.Millisecond, 500 * time.Millisecond},
		{1, "soon", 250 * time.Millisecond, 500 * time.Millisecond},
		{4, "", 2000 * time.Millisecond, 4000 * time.Millisecond},
		{5, "", 4000 * time.Millisecond, 8000 * time.Millisecond},
		{9, "", 4000 * time.Millisecond, 8000 * time.Millisecond},
	}
	for _, tc := range cases {
		for i := 0; i < 30; i++ {
			got := retryDelay(tc.attempt, tc.retry)
			if got < tc.min || got > tc.max {
				t.Fatalf("retryDelay(%d, %q) = %v，期望在 [%v, %v] 内", tc.attempt, tc.retry, got, tc.min, tc.max)
			}
		}
	}
}

func TestAPIMessages(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   string
	}{
		{520, "", "Cloudflare 520: the server returned an unknown error"},
		{521, "", "Cloudflare 521: the server refused the connection"},
		{525, "", "Cloudflare 525: the SSL handshake with the server failed"},
		{502, "", "HTTP 502"},
		{503, "  upstream unavailable\n", "upstream unavailable"},
		{404, "<html>\n<body>not here</body>\n</html>", "<html>\n<body>not here</body>\n</html>"},
	}
	for _, tc := range cases {
		_, msg := apiStatusMessage(tc.status, []byte(tc.body))
		if msg != tc.want {
			t.Errorf("apiStatusMessage(%d, %q) = %q，期望 %q", tc.status, tc.body, msg, tc.want)
		}
	}
	tag, msg := apiStatusMessage(429, []byte(`{"_tag":"RateLimitedError","message":"Too many tunnels"}`))
	if tag != "RateLimitedError" || msg != "RateLimitedError: Too many tunnels" {
		t.Errorf("JSON 错误解析异常: tag=%q msg=%q", tag, msg)
	}
}

func TestBridgeBackoff(t *testing.T) {
	for _, tc := range []struct {
		attempt int
		min     time.Duration
		max     time.Duration
	}{
		{0, 125 * time.Millisecond, 250 * time.Millisecond},
		{1, 250 * time.Millisecond, 500 * time.Millisecond},
		{5, 4000 * time.Millisecond, 8000 * time.Millisecond},
		{9, 15 * time.Second, 30 * time.Second},
		{20, 15 * time.Second, 30 * time.Second},
	} {
		for i := 0; i < 30; i++ {
			got := bridgeBackoff(tc.attempt)
			if got < tc.min || got > tc.max {
				t.Fatalf("bridgeBackoff(%d) = %v，期望在 [%v, %v] 内", tc.attempt, got, tc.min, tc.max)
			}
		}
	}
}

func TestGenerateKeyAndCSR(t *testing.T) {
	hostname := "demo.opentunnel.xyz"
	keyPEM, csrPEM, err := generateKeyAndCSR(hostname)
	if err != nil {
		t.Fatalf("生成密钥/CSR 失败: %v", err)
	}
	block, _ := pem.Decode([]byte(keyPEM))
	if block == nil || block.Type != "PRIVATE KEY" {
		t.Fatalf("私钥 PEM 格式异常: %+v", block)
	}
	if _, err := x509.ParsePKCS8PrivateKey(block.Bytes); err != nil {
		t.Fatalf("私钥无法解析为 PKCS#8: %v", err)
	}
	csrBlock, _ := pem.Decode([]byte(csrPEM))
	if csrBlock == nil || csrBlock.Type != "CERTIFICATE REQUEST" {
		t.Fatalf("CSR PEM 格式异常: %+v", csrBlock)
	}
	csr, err := x509.ParseCertificateRequest(csrBlock.Bytes)
	if err != nil {
		t.Fatalf("CSR 无法解析: %v", err)
	}
	if err := csr.CheckSignature(); err != nil {
		t.Fatalf("CSR 签名校验失败: %v", err)
	}
	if csr.Subject.CommonName != hostname {
		t.Errorf("CSR CN = %q，期望 %q", csr.Subject.CommonName, hostname)
	}
	sans := csr.DNSNames
	hasHost, hasWildcard := false, false
	for _, name := range sans {
		if name == hostname {
			hasHost = true
		}
		if name == "*."+hostname {
			hasWildcard = true
		}
	}
	if !hasHost || !hasWildcard {
		t.Errorf("CSR SAN = %v，期望包含 %s 和 *.%s", sans, hostname, hostname)
	}
	if csr.SignatureAlgorithm != x509.ECDSAWithSHA256 {
		t.Errorf("CSR 签名算法 = %v，期望 ECDSA-SHA256", csr.SignatureAlgorithm)
	}
}

func TestStorageRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tunnel")
	st := newIdentityStorage(dir)

	// pending 读写
	pending := &PendingIdentity{
		ID:            "tunnel123",
		Hostname:      "tunnel123.opentunnel.xyz",
		Route:         "abcdefghijklmnop",
		Token:         "tok_123",
		CSR:           "-----BEGIN CERTIFICATE REQUEST-----\n...",
		PrivateKeyPEM: []byte("KEY"),
	}
	if err := st.savePending(pending); err != nil {
		t.Fatalf("savePending 失败: %v", err)
	}
	gotPending, err := st.loadPending()
	if err != nil || gotPending == nil {
		t.Fatalf("loadPending 失败: %v", err)
	}
	if gotPending.ID != pending.ID || gotPending.Route != pending.Route || gotPending.Token != pending.Token || gotPending.CSR != pending.CSR {
		t.Errorf("pending 不一致: %+v", gotPending)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dir, "private-key.pem"))
		if err != nil {
			t.Fatalf("stat 私钥失败: %v", err)
		}
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			t.Errorf("私钥文件权限 %o 过宽，期望仅本用户可读", perm)
		}
	}

	// identity 读写（保存后应删除 pending.json）
	identity := &Identity{
		ID:                pending.ID,
		Hostname:          pending.Hostname,
		Route:             pending.Route,
		Token:             pending.Token,
		PrivateKeyPEM:     []byte("KEY"),
		CertificatePEM:    []byte("CERT"),
		ChainPEM:          []byte("CHAIN"),
		CertificateExpiry: time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	if err := st.saveIdentity(identity); err != nil {
		t.Fatalf("saveIdentity 失败: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pending.json")); !os.IsNotExist(err) {
		t.Errorf("保存完整身份后应删除 pending.json")
	}
	got, err := st.loadIdentity()
	if err != nil || got == nil {
		t.Fatalf("loadIdentity 失败: %v", err)
	}
	if got.ID != identity.ID || got.Hostname != identity.Hostname || got.Route != identity.Route ||
		got.Token != identity.Token || string(got.CertificatePEM) != "CERT" || string(got.ChainPEM) != "CHAIN" ||
		!got.CertificateExpiry.Equal(identity.CertificateExpiry) {
		t.Errorf("identity 不一致: %+v", got)
	}

	// removeAll 后应读不到身份
	if err := st.removeAll(); err != nil {
		t.Fatalf("removeAll 失败: %v", err)
	}
	if got, err := st.loadIdentity(); err != nil || got != nil {
		t.Errorf("removeAll 后 loadIdentity 应返回 nil, nil；实际 %v, %v", got, err)
	}
}

func TestBuildBridgeURL(t *testing.T) {
	got, err := buildBridgeURL("https://opentunnel.xyz", "abc")
	if err != nil || got != "wss://opentunnel.xyz/api/tunnel/abc/connect" {
		t.Errorf("buildBridgeURL 结果异常: %q, %v", got, err)
	}
	got, err = buildBridgeURL("http://127.0.0.1:9999/prefix/", "x y")
	if err != nil || !strings.HasPrefix(got, "ws://127.0.0.1:9999/prefix/api/tunnel/") || !strings.HasSuffix(got, "/connect") {
		t.Errorf("buildBridgeURL(http) 结果异常: %q, %v", got, err)
	}
	if _, err := buildBridgeURL("ftp://example.com", "a"); err == nil {
		t.Error("不支持的协议应返回错误")
	}
}
