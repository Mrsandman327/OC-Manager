package tunnel

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// TestSessionHTTP2 验证隧道内 HTTP 服务按 ALPN 协商 h2：
// 浏览器侧 TLS 握手应选中 h2，并通过同一条连接完成多个并发请求（由 ReverseProxy 转发到本机目标）。
func TestSessionHTTP2(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "h2-"+r.URL.Path)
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

	const hostname = "h2test.opentunnel.xyz"
	const route = "route2"
	keyPEM, certPEM := makeTestCert(t, hostname)
	expiry := time.Now().Add(24 * time.Hour)
	bundle, err := newCertBundle(certPEM, nil, keyPEM, expiry)
	if err != nil {
		t.Fatalf("构造隧道 TLS 证书失败: %v", err)
	}
	identity := &Identity{
		ID:                "h2test",
		Hostname:          hostname,
		Route:             route,
		Token:             "tok_h2",
		PrivateKeyPEM:     keyPEM,
		CertificatePEM:    certPEM,
		CertificateExpiry: expiry,
	}

	visitors := make(chan net.Conn, 2)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"opentunnel"}})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ws.SetReadLimit(1 << 20)
		ctx := context.Background()
		if _, data, err := ws.Read(ctx); err != nil {
			return
		} else {
			var attach attachMessage
			if json.Unmarshal(data, &attach) != nil || attach.Type != "attach" || attach.Token != identity.Token {
				return
			}
		}
		_ = ws.Write(ctx, websocket.MessageText, []byte(`{"type":"attached","session":"sess_h2","routes":["route2"],"heartbeat_ms":15000,"idle_timeout_ms":45000}`))

		// 单条公开连接（HTTP/2 多路复用）：conn=1
		var mu sync.Mutex
		conns := map[uint32]net.Conn{}
		visitorConn, relayConn := net.Pipe()
		mu.Lock()
		conns[1] = relayConn
		mu.Unlock()
		visitors <- visitorConn
		_ = ws.Write(ctx, websocket.MessageText, []byte(`{"type":"open","conn":1,"peer":"203.0.113.9","sni":"route2.h2test.opentunnel.xyz","alpn":"h2,http/1.1"}`))

		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				typ, data, err := ws.Read(ctx)
				if err != nil {
					return
				}
				if typ != websocket.MessageBinary {
					continue
				}
				cid, payload, ok := parseDataFrame(data)
				if !ok {
					continue
				}
				mu.Lock()
				rc := conns[cid]
				mu.Unlock()
				if rc != nil {
					_, _ = rc.Write(payload)
				}
			}
		}()
		go func() {
			buf := make([]byte, 16*1024)
			for {
				n, err := relayConn.Read(buf)
				if n > 0 {
					_ = ws.Write(ctx, websocket.MessageBinary, buildDataFrame(1, buf[:n]))
				}
				if err != nil {
					// 访客关闭连接：通知中继 end，让 channel 收尾
					_ = ws.Write(ctx, websocket.MessageText, []byte(`{"type":"end","conn":1,"reason":"visitor closed"}`))
					return
				}
			}
		}()
		<-done
		_ = relayConn.Close()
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

	select {
	case <-attachedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("等待 attach 超时")
	}

	serverName := route + "." + hostname
	tr := &http.Transport{
		ForceAttemptHTTP2: true,
		TLSClientConfig: &tls.Config{
			ServerName:         serverName,
			InsecureSkipVerify: true,
			NextProtos:         []string{"h2", "http/1.1"},
		},
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			var conn net.Conn
			select {
			case conn = <-visitors:
			case <-time.After(5 * time.Second):
				return nil, fmt.Errorf("等待模拟访客连接超时")
			}
			tlsConn := tls.Client(conn, &tls.Config{
				ServerName:         serverName,
				InsecureSkipVerify: true,
				NextProtos:         []string{"h2", "http/1.1"},
			})
			if err := tlsConn.Handshake(); err != nil {
				return nil, fmt.Errorf("TLS 握手失败: %w", err)
			}
			if proto := tlsConn.ConnectionState().NegotiatedProtocol; proto != "h2" {
				return nil, fmt.Errorf("ALPN 协商结果 = %q，期望 h2", proto)
			}
			return tlsConn, nil
		},
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	// 两个并发请求应复用同一条 h2 连接
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	for i := 0; i < 2; i++ {
		path := fmt.Sprintf("/req%d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get("https://" + serverName + path)
			if err != nil {
				errCh <- err
				return
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				errCh <- err
				return
			}
			if resp.ProtoMajor != 2 {
				errCh <- fmt.Errorf("响应协议 = %s，期望 HTTP/2", resp.Proto)
				return
			}
			if !strings.Contains(string(body), "h2-"+path) {
				errCh <- fmt.Errorf("响应体异常: %q", string(body))
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatal(err)
		}
	}

	cancel()
	select {
	case <-resultCh:
	case <-time.After(3 * time.Second):
		t.Fatal("停止会话后 run 未退出")
	}
}
