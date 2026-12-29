package tunnel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// opentunnel.xyz HTTP API 客户端。
//
// 对齐 docs/protocol.md 与 spec/vectors/api-retry.json：
//   - 默认地址 https://opentunnel.xyz，可用环境变量 OPENTUNNEL_API 覆盖（自建中继）
//   - 瞬时错误按指数退避重试：delay = min(250ms * 2^attempt, 8s)，在 [delay/2, delay] 间随机
//   - 有 Retry-After 响应头时按秒数等待（最多 8 秒），非数字则按普通退避
//   - 最多重试 6 次
//   - 幂等请求（GET/绑定同一 CSR）对网络错误、429、任意 5xx 重试；
//     创建/删除只对「请求不可能已到达」的状态重试：网络错误、429、503、521、522、523、525

const (
	defaultAPIBase       = "https://opentunnel.xyz"
	apiRetryBase         = 250 * time.Millisecond
	apiRetryMax          = 8 * time.Second
	apiRetryMaxRetries   = 6
	apiMaxBodyBytes      = 1 << 20
	apiRequestTimeout    = 30 * time.Second
	apiMaxRetryAfterSecs = 8
)

type apiRetryMode int

const (
	// retryIdempotent：可安全重复的请求（GET / 绑定已有 CSR）
	retryIdempotent apiRetryMode = iota
	// retryCreateDelete：创建/删除隧道，只在确定请求未到达时重试
	retryCreateDelete
)

// cloudflareMessages 是 Cloudflare 5xx 错误的友好说明（对齐 api-retry.json 的 messages）。
var cloudflareMessages = map[int]string{
	520: "Cloudflare 520: the server returned an unknown error",
	521: "Cloudflare 521: the server refused the connection",
	522: "Cloudflare 522: the connection to the server timed out",
	523: "Cloudflare 523: the server is unreachable",
	524: "Cloudflare 524: the server did not answer in time",
	525: "Cloudflare 525: the SSL handshake with the server failed",
	526: "Cloudflare 526: the server's certificate is invalid",
	527: "Cloudflare 527: the connection to the server failed",
}

// apiError 表示 API 返回的非 2xx 错误。
type apiError struct {
	Status     int
	Tag        string
	Message    string
	RetryAfter time.Duration
}

func (e *apiError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

// retryableStatus 判断该 HTTP 状态码在当前请求类型下是否应该重试。
func retryableStatus(status int, mode apiRetryMode) bool {
	if status == http.StatusTooManyRequests {
		return true
	}
	if mode == retryIdempotent {
		return status >= 500 && status <= 599
	}
	switch status {
	case 503, 521, 522, 523, 525:
		return true
	}
	return false
}

// retryDelay 计算第 attempt 次重试（从 0 开始）的等待时间。
// 返回的 ok 恒为 true；保留签名便于调用方统一处理。
func retryDelay(attempt int, retryAfter string) time.Duration {
	if retryAfter != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && secs >= 0 {
			if secs > apiMaxRetryAfterSecs {
				secs = apiMaxRetryAfterSecs
			}
			return time.Duration(secs) * time.Second
		}
	}
	base := apiRetryBase
	for i := 0; i < attempt && base < apiRetryMax; i++ {
		base *= 2
	}
	if base > apiRetryMax {
		base = apiRetryMax
	}
	half := base / 2
	if half <= 0 {
		return base
	}
	return half + time.Duration(rand.Int63n(int64(half)+1))
}

// apiStatusMessage 从错误响应体提取错误信息；Cloudflare 状态码使用固定说明。
func apiStatusMessage(status int, body []byte) (tag string, message string) {
	if msg, ok := cloudflareMessages[status]; ok {
		return "", msg
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 {
		var e struct {
			Tag     string `json:"_tag"`
			Message string `json:"message"`
		}
		if json.Unmarshal(trimmed, &e) == nil && (e.Tag != "" || e.Message != "") {
			switch {
			case e.Tag != "" && e.Message != "":
				return e.Tag, e.Tag + ": " + e.Message
			case e.Message != "":
				return "", e.Message
			default:
				return e.Tag, e.Tag
			}
		}
		return "", string(trimmed)
	}
	return "", fmt.Sprintf("HTTP %d", status)
}

// parseRetryAfterSeconds 解析 Retry-After 头（HTTP 允许描述/日期，协议里只出现秒数）。
func parseRetryAfterSeconds(value string) time.Duration {
	if value == "" {
		return 0
	}
	secs, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || secs < 0 {
		return 0
	}
	if secs > apiMaxRetryAfterSecs {
		secs = apiMaxRetryAfterSecs
	}
	return time.Duration(secs) * time.Second
}

// apiResponse 是成功响应的摘要。
type apiResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

type apiClient struct {
	base       string
	version    string
	httpClient *http.Client
}

func newAPIClient(base, version string, hc *http.Client) *apiClient {
	if strings.TrimSpace(base) == "" {
		base = os.Getenv("OPENTUNNEL_API")
	}
	if strings.TrimSpace(base) == "" {
		base = defaultAPIBase
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if version == "" {
		version = "0.1.0"
	}
	if hc == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		// 遵循 HTTPS_PROXY / HTTP_PROXY / ALL_PROXY / NO_PROXY 环境变量
		transport.Proxy = http.ProxyFromEnvironment
		hc = &http.Client{Timeout: apiRequestTimeout, Transport: transport}
	}
	return &apiClient{base: base, version: version, httpClient: hc}
}

// request 发送带重试的 HTTP 请求；非 2xx 返回 *apiError。
func (c *apiClient) request(ctx context.Context, method, path string, body []byte, bearer string, mode apiRetryMode) (*apiResponse, error) {
	for attempt := 0; ; attempt++ {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
		if err != nil {
			return nil, fmt.Errorf("构造 API 请求失败: %w", err)
		}
		req.Header.Set("User-Agent", "oc-manager-tunnel/"+c.version)
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if attempt >= apiRetryMaxRetries {
				return nil, fmt.Errorf("网络请求失败: %w", err)
			}
			if !sleepCtx(ctx, retryDelay(attempt, "")) {
				return nil, ctx.Err()
			}
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, apiMaxBodyBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			if attempt >= apiRetryMaxRetries {
				return nil, fmt.Errorf("读取 API 响应失败: %w", readErr)
			}
			if !sleepCtx(ctx, retryDelay(attempt, "")) {
				return nil, ctx.Err()
			}
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return &apiResponse{Status: resp.StatusCode, Header: resp.Header, Body: data}, nil
		}

		tag, msg := apiStatusMessage(resp.StatusCode, data)
		retryAfterHeader := resp.Header.Get("Retry-After")
		retryAfter := parseRetryAfterSeconds(retryAfterHeader)
		ae := &apiError{Status: resp.StatusCode, Tag: tag, Message: msg, RetryAfter: retryAfter}
		if retryableStatus(resp.StatusCode, mode) && attempt < apiRetryMaxRetries {
			if !sleepCtx(ctx, retryDelay(attempt, retryAfterHeader)) {
				return nil, ctx.Err()
			}
			continue
		}
		return nil, ae
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// tunnelInfo 是 API 返回的隧道信息。
type tunnelInfo struct {
	ID            string `json:"id"`
	Hostname      string `json:"hostname"`
	State         string `json:"state"`
	CertificateID string `json:"certificateID,omitempty"`
}

// certState 是证书状态联合类型（challenge / issuing / ready / failed）。
type certState struct {
	Type        string `json:"type"`
	Token       string `json:"token,omitempty"`
	Key         string `json:"key,omitempty"`
	Certificate string `json:"certificate,omitempty"`
	Chain       string `json:"chain,omitempty"`
	Expiry      string `json:"expiry,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

type certificateInfo struct {
	ID    string    `json:"id"`
	State certState `json:"state"`
}

// createTunnel 调用 POST /api/tunnel 创建隧道，返回隧道信息与一次性 token。
func (c *apiClient) createTunnel(ctx context.Context) (tunnelInfo, string, error) {
	resp, err := c.request(ctx, http.MethodPost, "/api/tunnel", []byte("{}"), "", retryCreateDelete)
	if err != nil {
		return tunnelInfo{}, "", err
	}
	var out struct {
		Tunnel tunnelInfo `json:"tunnel"`
		Token  string     `json:"token"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return tunnelInfo{}, "", fmt.Errorf("解析创建隧道响应失败: %w", err)
	}
	if out.Tunnel.ID == "" || out.Tunnel.Hostname == "" || out.Token == "" {
		return tunnelInfo{}, "", fmt.Errorf("创建隧道响应缺少必要字段")
	}
	return out.Tunnel, out.Token, nil
}

// getCertificate 查询证书状态；404（证书还不存在）返回 (nil, nil)。
func (c *apiClient) getCertificate(ctx context.Context, id, token string) (*certificateInfo, error) {
	path := "/api/tunnel/" + url.PathEscape(id) + "/certificate"
	resp, err := c.request(ctx, http.MethodGet, path, nil, token, retryIdempotent)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
			return nil, nil
		}
		return nil, err
	}
	var info certificateInfo
	if err := json.Unmarshal(resp.Body, &info); err != nil {
		return nil, fmt.Errorf("解析证书状态响应失败: %w", err)
	}
	return &info, nil
}

// bindCertificate 提交 CSR；已在进行中（409 CertificateInProgress）视为成功，交给轮询等待。
func (c *apiClient) bindCertificate(ctx context.Context, id, token, csr string) error {
	path := "/api/tunnel/" + url.PathEscape(id) + "/certificate"
	body, err := json.Marshal(map[string]string{"csr": csr})
	if err != nil {
		return fmt.Errorf("编码证书请求失败: %w", err)
	}
	_, err = c.request(ctx, http.MethodPost, path, body, token, retryIdempotent)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == http.StatusConflict && ae.Tag == "CertificateInProgressError" {
			return nil
		}
		return err
	}
	return nil
}

// deleteTunnel 删除隧道（重置隧道时调用）；404 视为已删除。
func (c *apiClient) deleteTunnel(ctx context.Context, id, token string) error {
	path := "/api/tunnel/" + url.PathEscape(id)
	_, err := c.request(ctx, http.MethodDelete, path, nil, token, retryCreateDelete)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
			return nil
		}
		return err
	}
	return nil
}
