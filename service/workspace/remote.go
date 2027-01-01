package workspace

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"
)

// ErrUnauthorized 表示远端 Web 服务返回 401（未登录或会话已过期）。
var ErrUnauthorized = errors.New("远端工作区需要登录")

const (
	// remoteCallTimeout 是普通远端接口调用的超时时间（OpenCode 接口可能较慢）。
	remoteCallTimeout = 120 * time.Second
	// remoteEventHeartbeatTimeout 是远端事件流心跳超时：对端 /events 每 15 秒发送一次
	// `: heartbeat` 注释行，连续 45 秒（3 个周期）收不到任意数据即判定连接失效并触发重连。
	remoteEventHeartbeatTimeout = 45 * time.Second
	// sseReadBuffer 是读取 SSE 事件行的缓冲大小（事件数据可能较大）。
	sseReadBuffer = 1 << 20
)

// httpStatusError 表示远端返回了非 2xx 的 HTTP 响应。
type httpStatusError struct {
	status int
	msg    string
}

func (e *httpStatusError) Error() string { return e.msg }

// isUnauthorizedError 判断错误是否表示未登录/密码错误（401 或 ErrUnauthorized）。
func isUnauthorizedError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrUnauthorized) {
		return true
	}
	var he *httpStatusError
	if errors.As(err, &he) {
		return he.status == http.StatusUnauthorized
	}
	return false
}

// remoteClient 是单个远端 OC Manager Web 服务的 HTTP 客户端，维护该节点的会话 Cookie。
type remoteClient struct {
	baseURL  string
	password string
	hc       *http.Client // 常规请求（带总超时）
	sseHC    *http.Client // SSE 长连接（不设总超时，由 context 取消）
}

// newRemoteClient 创建远端客户端；base 不为 nil 时复用其 Transport（测试注入）。
func newRemoteClient(baseURL, password string, base *http.Client) (*remoteClient, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport
	if base != nil && base.Transport != nil {
		transport = base.Transport
	}
	return &remoteClient{
		baseURL:  strings.TrimRight(baseURL, "/"),
		password: password,
		hc:       &http.Client{Jar: jar, Transport: transport, Timeout: remoteCallTimeout},
		sseHC:    &http.Client{Jar: jar, Transport: transport},
	}, nil
}

// responseError 读取远端错误响应体，转换为错误；密码错误等 401 会带 status=401。
func responseError(resp *http.Response, fallback string) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var payload struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &payload) == nil {
		msg := strings.TrimSpace(payload.Error)
		if msg == "" {
			msg = strings.TrimSpace(payload.Message)
		}
		if msg != "" {
			return &httpStatusError{status: resp.StatusCode, msg: msg}
		}
	}
	text := strings.TrimSpace(string(data))
	if text != "" && len(text) <= 300 {
		return &httpStatusError{status: resp.StatusCode, msg: text}
	}
	if fallback != "" {
		return &httpStatusError{status: resp.StatusCode, msg: fallback}
	}
	return &httpStatusError{status: resp.StatusCode, msg: resp.Status}
}

// login 用访问密码登录远端 Web 服务，成功后会话 Cookie 保存在 cookiejar 中。
func (c *remoteClient) login(ctx context.Context) error {
	body, err := json.Marshal(map[string]string{"password": c.password})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/auth/login", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("连接远端 OC 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	return responseError(resp, fmt.Sprintf("登录远端 OC 失败（HTTP %d）", resp.StatusCode))
}

// call 通过远端 /api/app-call 转发一次接口调用，返回解析后的 JSON 数据。
func (c *remoteClient) call(ctx context.Context, method string, args []json.RawMessage) (interface{}, error) {
	if args == nil {
		args = []json.RawMessage{}
	}
	payload, err := json.Marshal(map[string]interface{}{
		"method": method,
		"args":   args,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/app-call", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("连接远端 OC 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, ErrUnauthorized
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, responseError(resp, fmt.Sprintf("远端返回 HTTP %d", resp.StatusCode))
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("读取远端响应失败: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber() // 保留整数精度，避免大整数经 float64 丢精度
	var out interface{}
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("解析远端响应失败: %w", err)
	}
	return out, nil
}

// streamEvents 订阅远端 /events SSE 事件流，每收到一个事件回调 onEvent(name, data)。
// 返回 ErrUnauthorized 表示需要重新登录；其它错误表示连接中断。
func (c *remoteClient) streamEvents(ctx context.Context, onEvent func(name, data string)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/events", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.sseHC.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return ErrUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return responseError(resp, fmt.Sprintf("连接事件流失败（HTTP %d）", resp.StatusCode))
	}
	// SSE 读取放到独立 goroutine，主循环用 45 秒心跳超时控制：
	// 对端每 15 秒发一次 `: heartbeat` 注释行，只要收到任意行就重置计时器；
	// 连续 45 秒无任何数据（静默断网/隧道断流）即返回错误，由 runNode 置 offline 并退避重连。
	type streamLine struct {
		line string
		err  error
	}
	lines := make(chan streamLine, 1)
	done := make(chan struct{})
	defer close(done)
	go func() {
		reader := bufio.NewReaderSize(resp.Body, sseReadBuffer)
		for {
			line, err := reader.ReadString('\n')
			select {
			case lines <- streamLine{line: line, err: err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	eventName := ""
	var dataLines []string
	heartbeatTimer := time.NewTimer(remoteEventHeartbeatTimeout)
	defer heartbeatTimer.Stop()
	for {
		var next streamLine
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-heartbeatTimer.C:
			return errors.New("事件流心跳超时")
		case next = <-lines:
		}
		line, err := next.line, next.err
		if len(line) > 0 {
			line = strings.TrimRight(line, "\r\n")
			switch {
			case line == "":
				// 空行表示一个事件结束；没有 data 的注释/心跳事件不回调
				if len(dataLines) > 0 {
					name := eventName
					if name == "" {
						name = "message"
					}
					onEvent(name, strings.Join(dataLines, "\n"))
				}
				eventName = ""
				dataLines = dataLines[:0]
			case strings.HasPrefix(line, ":"):
				// 注释行（心跳）仅用于重置上面的心跳计时器
			case strings.HasPrefix(line, "event:"):
				eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				data := strings.TrimPrefix(line, "data:")
				data = strings.TrimPrefix(data, " ")
				dataLines = append(dataLines, data)
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, io.EOF) {
				return errors.New("事件流连接已断开")
			}
			return err
		}
		// 在本轮处理完（含同步 onEvent 回调）之后再重置心跳计时器，
		// 让 45 秒窗口只覆盖等待远端数据的时间，避免回调耗时被计入下一轮而误判超时。
		// Go 1.23+ 的 Timer.Reset 会丢弃可能已触发的旧值，无需 Stop/drain。
		heartbeatTimer.Reset(remoteEventHeartbeatTimeout)
	}
}

// normalizeRemoteURL 校验远端地址：仅允许 http/https 的站点根地址，并规范化主机名大小写。
func normalizeRemoteURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("远端地址不能为空")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("远端地址格式不正确")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("远端地址需要以 http:// 或 https:// 开头")
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", errors.New("远端地址缺少主机名")
	}
	if u.User != nil {
		return "", errors.New("远端地址不能包含用户名或密码")
	}
	if p := strings.Trim(u.Path, "/"); p != "" {
		return "", errors.New("远端地址请填写站点根地址（不要带路径）")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("远端地址请填写站点根地址（不要带查询参数）")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return "", errors.New("远端地址缺少主机名")
	}
	if strings.Contains(host, ":") {
		// IPv6 地址需要加方括号
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" {
		host += ":" + port
	}
	return scheme + "://" + host, nil
}

// canonicalHostPort 返回地址对应的 host:port（忽略协议差异），用于判断是否与当前本机 Web 服务相同。
func canonicalHostPort(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		default:
			port = "443"
		}
	}
	return host + ":" + port
}
