package tunnel

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// makeTestCert 生成测试用自签证书（CN=hostname，SAN=hostname + *.hostname）。
func makeTestCert(t *testing.T, hostname string) (keyPEM, certPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成测试密钥失败: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: hostname},
		DNSNames:              []string{hostname, "*." + hostname},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("生成测试证书失败: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("导出测试私钥失败: %v", err)
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return keyPEM, certPEM
}

// TestSessionTLSForward 端到端验证：
// 假中继 WebSocket → session（attach/open/帧收发）→ 本地 TLS 终结 → 转发到本机 HTTP 服务 → 响应回传。
func TestSessionTLSForward(t *testing.T) {
	// 本机目标 HTTP 服务（模拟页面 Web 服务）
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello-from-local")
	}))
	defer upstream.Close()
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("解析上游地址失败: %v", err)
	}
	target, err := ParseTarget(u.Host)
	if err != nil {
		t.Fatalf("解析转发目标失败: %v", err)
	}

	const hostname = "testid.opentunnel.xyz"
	const route = "route1"
	keyPEM, certPEM := makeTestCert(t, hostname)
	expiry := time.Now().Add(24 * time.Hour)
	bundle, err := newCertBundle(certPEM, nil, keyPEM, expiry)
	if err != nil {
		t.Fatalf("构造隧道 TLS 证书失败: %v", err)
	}
	identity := &Identity{
		ID:                "testid",
		Hostname:          hostname,
		Route:             route,
		Token:             "tok_test",
		PrivateKeyPEM:     keyPEM,
		CertificatePEM:    certPEM,
		CertificateExpiry: expiry,
	}

	visitors := make(chan net.Conn, 1)
	attachErr := make(chan error, 1)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"opentunnel"}})
		if err != nil {
			attachErr <- fmt.Errorf("accept 失败: %w", err)
			return
		}
		defer ws.CloseNow()
		ws.SetReadLimit(1 << 20)
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		typ, data, err := ws.Read(ctx)
		cancel()
		if err != nil || typ != websocket.MessageText {
			attachErr <- fmt.Errorf("读取 attach 失败: %v", err)
			return
		}
		var attach attachMessage
		if err := json.Unmarshal(data, &attach); err != nil {
			attachErr <- fmt.Errorf("解析 attach 失败: %v", err)
			return
		}
		if attach.Type != "attach" || attach.Token != identity.Token || attach.Transport != "ws" ||
			len(attach.Routes) != 1 || attach.Routes[0] != route || attach.Client.MaxConns != bridgeMaxConns {
			attachErr <- fmt.Errorf("attach 内容不符合预期: %+v", attach)
			return
		}
		writeCtx := context.Background()
		_ = ws.Write(writeCtx, websocket.MessageText, []byte(`{"type":"attached","session":"sess_1","routes":["route1"],"heartbeat_ms":15000,"idle_timeout_ms":45000}`))
		_ = ws.Write(writeCtx, websocket.MessageText, []byte(`{"type":"open","conn":1,"peer":"203.0.113.9","sni":"route1.testid.opentunnel.xyz","alpn":"http/1.1"}`))

		visitorConn, relayConn := net.Pipe()
		defer relayConn.Close()
		visitors <- visitorConn

		// relayConn（访客侧字节）→ WebSocket 二进制帧
		go func() {
			buf := make([]byte, 16*1024)
			for {
				n, err := relayConn.Read(buf)
				if n > 0 {
					if werr := ws.Write(writeCtx, websocket.MessageBinary, buildDataFrame(1, buf[:n])); werr != nil {
						return
					}
				}
				if err != nil {
					_ = ws.Write(writeCtx, websocket.MessageText, []byte(`{"type":"end","conn":1}`))
					return
				}
			}
		}()

		// WebSocket 二进制帧 → relayConn
		for {
			typ, data, err := ws.Read(writeCtx)
			if err != nil {
				return
			}
			if typ != websocket.MessageBinary {
				continue
			}
			conn, payload, ok := parseDataFrame(data)
			if ok && conn == 1 {
				if _, werr := relayConn.Write(payload); werr != nil {
					return
				}
			}
		}
	}))
	defer relay.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attachedCh := make(chan struct{}, 1)
	sess, err := newSession(sessionConfig{
		ctx:        ctx,
		identity:   identity,
		route:      route,
		target:     target,
		apiBase:    relay.URL,
		version:    "0.1.0",
		httpClient: relay.Client(),
		certProvider: func() *certBundle {
			return bundle
		},
		hooks: sessionHooks{
			onAttached: func(string) {
				select {
				case attachedCh <- struct{}{}:
				default:
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("创建 session 失败: %v", err)
	}
	resultCh := make(chan sessionResult, 1)
	go func() { resultCh <- sess.run() }()

	// 等 attach 成功
	select {
	case <-attachedCh:
	case err := <-attachErr:
		t.Fatalf("attach 失败: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("等待 attach 超时")
	}

	// 拿到访客侧连接，完成 TLS 握手并发送 HTTP 请求
	var visitorConn net.Conn
	select {
	case visitorConn = <-visitors:
	case <-time.After(5 * time.Second):
		t.Fatal("等待模拟访客连接超时")
	}
	defer visitorConn.Close()

	clientTLS := tls.Client(visitorConn, &tls.Config{
		ServerName:         route + "." + hostname,
		InsecureSkipVerify: true, // 测试自签证书
		NextProtos:         []string{"http/1.1"},
	})
	reqDone := make(chan error, 1)
	go func() {
		if err := clientTLS.Handshake(); err != nil {
			reqDone <- fmt.Errorf("TLS 握手失败: %w", err)
			return
		}
		_, err := io.WriteString(clientTLS, "GET /hello HTTP/1.1\r\nHost: "+route+"."+hostname+"\r\nConnection: close\r\n\r\n")
		if err != nil {
			reqDone <- fmt.Errorf("发送请求失败: %w", err)
			return
		}
		respBytes, err := io.ReadAll(clientTLS)
		if err != nil {
			reqDone <- fmt.Errorf("读取响应失败: %w", err)
			return
		}
		resp := string(respBytes)
		if !strings.Contains(resp, "200") || !strings.Contains(resp, "hello-from-local") {
			reqDone <- fmt.Errorf("响应不符合预期: %q", resp)
			return
		}
		reqDone <- nil
	}()
	select {
	case err := <-reqDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("等待 HTTP 响应超时")
	}

	// 停止会话，确认能干净退出
	cancel()
	select {
	case <-resultCh:
	case <-time.After(3 * time.Second):
		t.Fatal("停止会话后 run 未退出")
	}
}
