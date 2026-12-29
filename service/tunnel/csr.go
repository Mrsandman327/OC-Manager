package tunnel

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"time"
)

// 证书相关工具：P-256 密钥 + PKCS#10 CSR（PEM），以及把隧道身份转换成 tls.Certificate。
// 对齐协议：CN=<hostname>，SAN 为 <hostname> 与 *.<hostname>，ECDSA-SHA256。

// generateKeyAndCSR 生成 P-256 私钥（PKCS#8 PEM）与证书签名请求（CSR PEM）。
func generateKeyAndCSR(hostname string) (privateKeyPEM []byte, csrPEM string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, "", fmt.Errorf("生成证书密钥失败: %w", err)
	}
	template := &x509.CertificateRequest{
		Subject:            pkix.Name{CommonName: hostname},
		DNSNames:           []string{hostname, "*." + hostname},
		SignatureAlgorithm: x509.ECDSAWithSHA256,
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, template, key)
	if err != nil {
		return nil, "", fmt.Errorf("生成证书请求失败: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, "", fmt.Errorf("导出证书私钥失败: %w", err)
	}
	privateKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	csrPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
	return privateKeyPEM, csrPEM, nil
}

// joinCertChain 拼接叶子证书与证书链（tls.X509KeyPair 接受多段 PEM）。
func joinCertChain(certificatePEM, chainPEM []byte) []byte {
	cert := bytes.TrimSpace(certificatePEM)
	chain := bytes.TrimSpace(chainPEM)
	if len(chain) == 0 {
		return cert
	}
	out := make([]byte, 0, len(cert)+1+len(chain))
	out = append(out, cert...)
	out = append(out, '\n')
	out = append(out, chain...)
	return out
}

// buildTLSCertificate 用隧道身份里的证书/私钥构造 tls.Certificate。
func buildTLSCertificate(certificatePEM, chainPEM, privateKeyPEM []byte) (tls.Certificate, error) {
	if len(certificatePEM) == 0 || len(privateKeyPEM) == 0 {
		return tls.Certificate{}, fmt.Errorf("隧道证书或私钥为空")
	}
	cert, err := tls.X509KeyPair(joinCertChain(certificatePEM, chainPEM), privateKeyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("加载隧道证书失败: %w", err)
	}
	return cert, nil
}

// newCertBundle 构造共享的隧道 TLS 配置。
// 同一份 tls.Config 在多个连接间复用，Go 的 TLS 会话票据（session ticket）才能生效，
// 浏览器新建连接时可走 TLS session resumption，减少完整握手往返。
// NextProtos 同时声明 h2 与 http/1.1：隧道内 HTTP 服务会按 ALPN 自动选择 HTTP/2 多路复用。
func newCertBundle(certificatePEM, chainPEM, privateKeyPEM []byte, expiry time.Time) (*certBundle, error) {
	cert, err := buildTLSCertificate(certificatePEM, chainPEM, privateKeyPEM)
	if err != nil {
		return nil, err
	}
	return &certBundle{
		expiry: expiry,
		conf: &tls.Config{
			Certificates: []tls.Certificate{cert},
			NextProtos:   []string{"h2", "http/1.1"},
			MinVersion:   tls.VersionTLS12,
		},
	}, nil
}

// parseCertificateExpiry 从 PEM 叶子证书解析到期时间（API 未给出 expiry 时兜底）。
func parseCertificateExpiry(certificatePEM []byte) time.Time {
	block, _ := pem.Decode(certificatePEM)
	if block == nil {
		return time.Time{}
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}
	}
	return cert.NotAfter
}
