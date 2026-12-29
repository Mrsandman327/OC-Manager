package tunnel

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestEnsureIdentityProvision 用假 API 验证首次建隧道 + CSR 申请 + 轮询证书 + 本地落盘的完整流程。
func TestEnsureIdentityProvision(t *testing.T) {
	const (
		hostname = "tid.opentunnel.xyz"
		tunnelID = "tid"
		token    = "tok_abc"
	)
	expiry := time.Now().Add(90 * 24 * time.Hour).UTC().Truncate(time.Second)

	var (
		createCount, bindCount, certGetCount atomic.Int32
		certMu                               sync.Mutex
		issuedCertPEM                        []byte
	)
	apiMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/tunnel":
			createCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, fmt.Sprintf(`{"tunnel":{"id":%q,"hostname":%q,"state":"offline"},"token":%q}`, tunnelID, hostname, token))
		case r.Method == http.MethodPost && r.URL.Path == "/api/tunnel/"+tunnelID+"/certificate":
			if got := r.Header.Get("Authorization"); got != "Bearer "+token {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			body, _ := io.ReadAll(r.Body)
			var payload struct {
				CSR string `json:"csr"`
			}
			if err := json.Unmarshal(body, &payload); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			block, _ := pem.Decode([]byte(payload.CSR))
			if block == nil || block.Type != "CERTIFICATE REQUEST" {
				http.Error(w, "bad csr", http.StatusBadRequest)
				return
			}
			csr, err := x509.ParseCertificateRequest(block.Bytes)
			if err != nil || csr.CheckSignature() != nil {
				http.Error(w, "bad csr", http.StatusBadRequest)
				return
			}
			if csr.Subject.CommonName != hostname {
				http.Error(w, "bad cn", http.StatusBadRequest)
				return
			}
			// 用 CSR 里的公钥签发测试证书（模拟 ACME 服务端），保证与客户端私钥匹配
			signerKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			tmpl := &x509.Certificate{
				SerialNumber:          big.NewInt(1),
				Subject:               pkix.Name{CommonName: hostname},
				DNSNames:              []string{hostname, "*." + hostname},
				NotBefore:             time.Now().Add(-time.Hour),
				NotAfter:              expiry,
				KeyUsage:              x509.KeyUsageDigitalSignature,
				ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
				BasicConstraintsValid: true,
			}
			der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, csr.PublicKey, signerKey)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			certMu.Lock()
			issuedCertPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
			certMu.Unlock()
			bindCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"id":"cert_1","state":{"type":"issuing"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/tunnel/"+tunnelID+"/certificate":
			if got := r.Header.Get("Authorization"); got != "Bearer "+token {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			n := certGetCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_, _ = io.WriteString(w, `{"id":"cert_1","state":{"type":"issuing"}}`)
				return
			}
			certMu.Lock()
			certText := string(issuedCertPEM)
			certMu.Unlock()
			_, _ = io.WriteString(w, fmt.Sprintf(`{"id":"cert_1","state":{"type":"ready","certificate":%q,"chain":"","expiry":%q}}`, certText, expiry.Format(time.RFC3339)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiMock.Close()

	dir := filepath.Join(t.TempDir(), "tunnel")
	m := NewManager(Options{DataDir: dir, APIBase: apiMock.URL, Version: "test", HTTPClient: apiMock.Client()})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id, err := m.ensureIdentity(ctx)
	if err != nil {
		t.Fatalf("ensureIdentity 失败: %v", err)
	}
	if id.ID != tunnelID || id.Hostname != hostname || id.Token != token {
		t.Fatalf("身份字段异常: %+v", id)
	}
	if !IsValidRoute(id.Route) || id.Route == RootRoute {
		t.Fatalf("route 非法: %q", id.Route)
	}
	if !id.CertificateExpiry.Equal(expiry) {
		t.Fatalf("证书到期时间 = %v，期望 %v", id.CertificateExpiry, expiry)
	}
	if createCount.Load() != 1 || bindCount.Load() != 1 || certGetCount.Load() < 2 {
		t.Fatalf("API 调用次数异常: create=%d bind=%d getCert=%d", createCount.Load(), bindCount.Load(), certGetCount.Load())
	}

	// 验证本地身份文件已持久化、pending.json 已清理
	loaded, err := m.storage.loadIdentity()
	if err != nil || loaded == nil {
		t.Fatalf("loadIdentity 失败: %v", err)
	}
	if loaded.Route != id.Route {
		t.Errorf("持久化 route 不一致: %q vs %q", loaded.Route, id.Route)
	}
	if pending, _ := m.storage.loadPending(); pending != nil {
		t.Error("证书签发完成后 pending.json 应被删除")
	}

	// 第二次 ensureIdentity 应复用已有身份（不再创建/绑定，只查询证书状态）
	prevCreate, prevBind := createCount.Load(), bindCount.Load()
	id2, err := m.ensureIdentity(ctx)
	if err != nil {
		t.Fatalf("第二次 ensureIdentity 失败: %v", err)
	}
	if id2.ID != id.ID || id2.Route != id.Route {
		t.Errorf("第二次返回身份不一致: %+v", id2)
	}
	if createCount.Load() != prevCreate || bindCount.Load() != prevBind {
		t.Errorf("已有身份不应重新创建/绑定: create=%d bind=%d", createCount.Load(), bindCount.Load())
	}
}
