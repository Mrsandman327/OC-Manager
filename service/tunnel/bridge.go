package tunnel

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// 桥接协议（WebSocket）客户端实现。
//
// 对齐 opentunnel docs/protocol.md 与 spec/vectors/{frames,control}.json：
//   - 连接 wss://<api>/api/tunnel/<id>/connect，子协议 opentunnel
//   - 文本帧为 JSON 控制消息，二进制帧为 u32_be 连接号 + ≤32KiB 负载
//   - 首条消息 attach（10 秒内），收到 attached 后开始心跳（ping/pong）
//   - 发送队列有上限（1MiB 高水位），控制消息优先于数据帧，避免读循环被数据阻塞

const (
	bridgeSubprotocol        = "opentunnel"
	bridgeMaxConns           = 256
	dataFrameConnIDSize      = 4
	dataFrameMaxPayload      = 32768
	bridgeWSReadLimit        = 1 << 20 // 大于 4+32768，避免默认 32KiB 限制截断最大数据帧
	outboundHighWaterMark    = 1024 * 1024
	bridgeAttachTimeout      = 10 * time.Second
	bridgeBackoffMin         = 250 * time.Millisecond
	bridgeBackoffMax         = 30 * time.Second
	bridgeDefaultHeartbeatMS = 15000
	bridgeDefaultIdleMS      = 45000
	bridgeDialTimeout        = 10 * time.Second
)

// ---- 控制消息（客户端 → 服务端） ----

type attachClientInfo struct {
	Version  string `json:"version"`
	MaxConns int    `json:"max_conns"`
}

type attachMessage struct {
	Type      string           `json:"type"`
	Token     string           `json:"token"`
	Transport string           `json:"transport"`
	Routes    []string         `json:"routes"`
	Client    attachClientInfo `json:"client"`
}

type pingMessage struct {
	Type     string `json:"type"`
	TimeSent int64  `json:"time_sent"`
}

type pongMessage struct {
	Type     string `json:"type"`
	TimeSent int64  `json:"time_sent"`
}

type endMessage struct {
	Type string `json:"type"`
	Conn uint32 `json:"conn"`
}

type resetMessage struct {
	Type string `json:"type"`
	Conn uint32 `json:"conn"`
	Code string `json:"code"`
}

// ---- 控制消息（服务端 → 客户端） ----

type serverControl struct {
	Type          string
	Session       string
	Routes        []string
	HeartbeatMS   int
	IdleTimeoutMS int
	Code          string
	TimeSent      int64
	Conn          uint32
	Peer          string
	SNI           string
	ALPN          string
	Reason        string
}

// parseServerControl 解析服务端文本控制帧；未知/不合法的消息返回 false（按协议忽略）。
func parseServerControl(text string) (serverControl, bool) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &raw); err != nil || raw == nil {
		return serverControl{}, false
	}
	var typ string
	if !decodeRequiredString(raw, "type", &typ) {
		return serverControl{}, false
	}
	msg := serverControl{Type: typ}
	reqString := func(key string) (string, bool) {
		var s string
		if !decodeRequiredString(raw, key, &s) {
			return "", false
		}
		return s, true
	}
	reqInt64 := func(key string) (int64, bool) {
		v, ok := raw[key]
		if !ok {
			return 0, false
		}
		var n int64
		if err := json.Unmarshal(v, &n); err != nil {
			return 0, false
		}
		return n, true
	}
	reqUint32 := func(key string) (uint32, bool) {
		n, ok := reqInt64(key)
		if !ok || n < 0 || n > 0xffffffff {
			return 0, false
		}
		return uint32(n), true
	}
	reqInt := func(key string) (int, bool) {
		n, ok := reqInt64(key)
		if !ok || n < 0 || n > 1<<31-1 {
			return 0, false
		}
		return int(n), true
	}
	reqStrings := func(key string) ([]string, bool) {
		v, ok := raw[key]
		if !ok {
			return nil, false
		}
		var arr []string
		if err := json.Unmarshal(v, &arr); err != nil || arr == nil {
			return nil, false
		}
		return arr, true
	}

	switch typ {
	case "attached":
		session, ok := reqString("session")
		if !ok {
			return serverControl{}, false
		}
		routes, ok := reqStrings("routes")
		if !ok {
			return serverControl{}, false
		}
		hb, ok := reqInt("heartbeat_ms")
		if !ok {
			return serverControl{}, false
		}
		idle, ok := reqInt("idle_timeout_ms")
		if !ok {
			return serverControl{}, false
		}
		msg.Session, msg.Routes, msg.HeartbeatMS, msg.IdleTimeoutMS = session, routes, hb, idle
		return msg, true
	case "attach_error":
		code, ok := reqString("code")
		if !ok {
			return serverControl{}, false
		}
		msg.Code = code
		return msg, true
	case "open":
		conn, ok := reqUint32("conn")
		if !ok {
			return serverControl{}, false
		}
		peer, ok := reqString("peer")
		if !ok {
			return serverControl{}, false
		}
		sni, ok := reqString("sni")
		if !ok {
			return serverControl{}, false
		}
		alpn, ok := reqString("alpn")
		if !ok {
			return serverControl{}, false
		}
		msg.Conn, msg.Peer, msg.SNI, msg.ALPN = conn, peer, sni, alpn
		return msg, true
	case "ping", "pong":
		ts, ok := reqInt64("time_sent")
		if !ok {
			return serverControl{}, false
		}
		msg.TimeSent = ts
		return msg, true
	case "drain":
		reason, ok := reqString("reason")
		if !ok {
			return serverControl{}, false
		}
		msg.Reason = reason
		return msg, true
	case "end":
		conn, ok := reqUint32("conn")
		if !ok {
			return serverControl{}, false
		}
		msg.Conn = conn
		return msg, true
	case "reset":
		conn, ok := reqUint32("conn")
		if !ok {
			return serverControl{}, false
		}
		code, ok := reqString("code")
		if !ok {
			return serverControl{}, false
		}
		msg.Conn, msg.Code = conn, code
		return msg, true
	default:
		// 未知类型按协议忽略，兼容未来新增消息
		return serverControl{}, false
	}
}

func decodeRequiredString(raw map[string]json.RawMessage, key string, out *string) bool {
	v, ok := raw[key]
	if !ok {
		return false
	}
	if err := json.Unmarshal(v, out); err != nil {
		return false
	}
	return true
}

// ---- 二进制数据帧 ----

// buildDataFrame 构造二进制数据帧：大端 u32 连接号 + 负载。
func buildDataFrame(conn uint32, payload []byte) []byte {
	frame := make([]byte, dataFrameConnIDSize+len(payload))
	binary.BigEndian.PutUint32(frame[:dataFrameConnIDSize], conn)
	copy(frame[dataFrameConnIDSize:], payload)
	return frame
}

// parseDataFrame 解析二进制数据帧；长度不足 4 字节返回 false。
func parseDataFrame(frame []byte) (conn uint32, payload []byte, ok bool) {
	if len(frame) < dataFrameConnIDSize {
		return 0, nil, false
	}
	return binary.BigEndian.Uint32(frame[:dataFrameConnIDSize]), frame[dataFrameConnIDSize:], true
}

// ---- 会话结果与 hooks ----

type sessionEndKind int

const (
	sessionEndShutdown sessionEndKind = iota
	sessionEndFatal
	sessionEndRetry
)

type sessionResult struct {
	kind     sessionEndKind
	err      string
	attached bool
}

type sessionHooks struct {
	onAttached  func(sessionID string)
	onConnCount func(int)
}

// certBundle 是当前生效的隧道 TLS 配置（续期后整体替换，供新连接使用）。
type certBundle struct {
	conf   *tls.Config
	expiry time.Time
}

type sessionConfig struct {
	ctx          context.Context
	identity     *Identity
	route        string
	target       Target
	apiBase      string
	version      string
	httpClient   *http.Client
	wsURL        string
	certProvider func() *certBundle
	hooks        sessionHooks
}

type session struct {
	parentCtx    context.Context
	ctx          context.Context
	cancel       context.CancelFunc
	identity     *Identity
	route        string
	target       Target
	version      string
	wsURL        string
	httpClient   *http.Client
	certProvider func() *certBundle
	hooks        sessionHooks

	ws *websocket.Conn

	writeMu     sync.Mutex
	writeCond   *sync.Cond
	ctrlQueue   [][]byte
	dataQueue   [][]byte
	queuedBytes int
	writeClosed bool
	writerDone  chan struct{}

	channelsMu sync.Mutex
	channels   map[uint32]*channel

	// 隧道内 HTTP 服务：channel 完成本地 TLS 终结后交给它，由 ReverseProxy 转发到本机 Web 服务。
	// 支持 HTTP/2（h2 多路复用）与 HTTP/1.1；SSE 仍可流式返回。
	httpSrv  *http.Server
	httpLn   *channelListener
	httpDone chan struct{}

	lastReceived atomic.Int64
	attached     atomic.Bool

	resultOnce sync.Once
	result     sessionResult
	resultCh   chan struct{}
}

// buildBridgeURL 把 API 基础地址转换为桥接 WebSocket 地址。
func buildBridgeURL(apiBase, tunnelID string) (string, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(apiBase), "/"))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("解析中继地址失败: %v", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("不支持的隧道地址协议: %s", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/tunnel/" + url.PathEscape(tunnelID) + "/connect"
	return u.String(), nil
}

func newSession(cfg sessionConfig) (*session, error) {
	wsURL := cfg.wsURL
	if wsURL == "" {
		var err error
		wsURL, err = buildBridgeURL(cfg.apiBase, cfg.identity.ID)
		if err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithCancel(cfg.ctx)
	s := &session{
		parentCtx:    cfg.ctx,
		ctx:          ctx,
		cancel:       cancel,
		identity:     cfg.identity,
		route:        cfg.route,
		target:       cfg.target,
		version:      cfg.version,
		wsURL:        wsURL,
		httpClient:   cfg.httpClient,
		certProvider: cfg.certProvider,
		hooks:        cfg.hooks,
		channels:     make(map[uint32]*channel),
		resultCh:     make(chan struct{}),
	}
	if s.version == "" {
		s.version = "0.1.0"
	}
	s.writeCond = sync.NewCond(&s.writeMu)
	return s, nil
}

// run 执行一次桥接会话（连接 → attach → 收发帧）直到结束，返回结束原因。
func (s *session) run() sessionResult {
	dialCtx, cancelDial := context.WithTimeout(s.parentCtx, bridgeDialTimeout)
	ws, resp, err := websocket.Dial(dialCtx, s.wsURL, &websocket.DialOptions{
		Subprotocols: []string{bridgeSubprotocol},
		HTTPClient:   s.httpClient,
		HTTPHeader:   http.Header{"User-Agent": []string{"oc-manager-tunnel/" + s.version}},
	})
	cancelDial()
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		res := sessionResult{kind: sessionEndRetry, err: "连接远程中继失败: " + err.Error()}
		if s.parentCtx.Err() != nil {
			res = sessionResult{kind: sessionEndShutdown}
		}
		// 关闭 resultCh，让监听父 ctx 的协程退出（避免重连期间 goroutine 泄漏）
		s.finish(res)
		return res
	}
	ws.SetReadLimit(bridgeWSReadLimit)
	s.ws = ws
	s.lastReceived.Store(time.Now().UnixMilli())

	s.writeMu.Lock()
	s.writerDone = make(chan struct{})
	s.writeMu.Unlock()
	go s.writeLoop()

	// 父 ctx 取消（用户停止）时立刻中断当前会话；在 ws 赋值之后启动，避免并发读写 s.ws
	go func() {
		select {
		case <-s.parentCtx.Done():
			s.finish(sessionResult{kind: sessionEndShutdown})
		case <-s.resultCh:
		}
	}()

	// 启动隧道内 HTTP 服务（本地 TLS 连接交给它做 HTTP/2 或 HTTP/1.1 反向代理）
	s.startHTTPServer()

	// 连接建立后立即发送 attach（协议要求 10 秒内）
	s.sendControl(attachMessage{
		Type:      "attach",
		Token:     s.identity.Token,
		Transport: "ws",
		Routes:    []string{s.route},
		Client:    attachClientInfo{Version: s.version, MaxConns: bridgeMaxConns},
	})

	attachTimer := time.AfterFunc(bridgeAttachTimeout, func() {
		if !s.attached.Load() {
			s.finish(sessionResult{kind: sessionEndRetry, err: "连接中继超时（未收到 attached）", attached: false})
		}
	})

	for {
		typ, data, readErr := ws.Read(s.ctx)
		if readErr != nil {
			s.finishFromReadError(readErr)
			break
		}
		s.lastReceived.Store(time.Now().UnixMilli())
		switch typ {
		case websocket.MessageText:
			s.handleControl(string(data))
		case websocket.MessageBinary:
			conn, payload, ok := parseDataFrame(data)
			if !ok {
				continue
			}
			s.channelsMu.Lock()
			ch := s.channels[conn]
			s.channelsMu.Unlock()
			if ch != nil {
				ch.push(payload)
			}
		}
	}

	attachTimer.Stop()
	s.cleanup()
	return s.endResult()
}

// finish 记录会话结果并立即中断连接（幂等，只生效一次）。
func (s *session) finish(res sessionResult) {
	s.resultOnce.Do(func() {
		s.result = res
		close(s.resultCh)
		s.cancel()
		if s.ws != nil {
			s.ws.CloseNow()
		}
	})
}

func (s *session) finishFromReadError(err error) {
	if s.parentCtx.Err() != nil || s.ctx.Err() != nil {
		s.finish(sessionResult{kind: sessionEndShutdown})
		return
	}
	msg := "中继连接已断开"
	if status := websocket.CloseStatus(err); status != -1 {
		msg = fmt.Sprintf("中继连接已关闭 (%d)", int(status))
	} else if err != nil && !errors.Is(err, context.Canceled) {
		msg = "中继连接中断: " + err.Error()
	}
	s.finish(sessionResult{kind: sessionEndRetry, err: msg, attached: s.attached.Load()})
}

func (s *session) endResult() sessionResult {
	select {
	case <-s.resultCh:
		return s.result
	default:
	}
	if s.parentCtx.Err() != nil {
		return sessionResult{kind: sessionEndShutdown}
	}
	return sessionResult{kind: sessionEndRetry, err: "中继连接已断开", attached: s.attached.Load()}
}

// startHTTPServer 启动会话内的 HTTP 反向代理服务：
// 每个 channel 完成 TLS 终结后作为一条连接进入 http.Server；
// ALPN 协商 h2 时浏览器可在一条连接上复用所有请求/SSE，避免多次 WAN 握手。
func (s *session) startHTTPServer() {
	ln := newChannelListener()
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: s.target.Addr()})
	proxy.Transport = &http.Transport{
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: upstreamDialTimeout}).DialContext,
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
	}
	srv := &http.Server{Handler: proxy}
	s.httpLn = ln
	s.httpSrv = srv
	s.httpDone = make(chan struct{})
	go func() {
		defer close(s.httpDone)
		_ = srv.Serve(ln)
	}()
}

// acceptChannelConn 把完成 TLS 握手的连接交给隧道内 HTTP 服务。
func (s *session) acceptChannelConn(conn net.Conn) bool {
	if s.httpLn == nil {
		return false
	}
	return s.httpLn.put(conn)
}

// cleanup 读循环结束后：关闭写循环与隧道内 HTTP 服务、销毁所有转发连接。
func (s *session) cleanup() {
	s.writeMu.Lock()
	s.writeClosed = true
	s.writeCond.Broadcast()
	writerDone := s.writerDone
	s.writeMu.Unlock()
	if writerDone != nil {
		<-writerDone
	}
	if s.httpSrv != nil {
		_ = s.httpSrv.Close()
		if s.httpDone != nil {
			<-s.httpDone
		}
	}

	s.channelsMu.Lock()
	chs := make([]*channel, 0, len(s.channels))
	for _, ch := range s.channels {
		chs = append(chs, ch)
	}
	s.channels = make(map[uint32]*channel)
	s.channelsMu.Unlock()
	for _, ch := range chs {
		ch.destroy()
	}
	if s.hooks.onConnCount != nil {
		s.hooks.onConnCount(0)
	}
}

// writeLoop 串行写 WebSocket：优先发送控制帧（JSON 文本），再发送数据帧（二进制）。
func (s *session) writeLoop() {
	defer close(s.writerDone)
	for {
		s.writeMu.Lock()
		for len(s.ctrlQueue) == 0 && len(s.dataQueue) == 0 && !s.writeClosed {
			s.writeCond.Wait()
		}
		if s.writeClosed {
			s.writeMu.Unlock()
			return
		}
		var msg []byte
		var typ websocket.MessageType
		if len(s.ctrlQueue) > 0 {
			msg = s.ctrlQueue[0]
			s.ctrlQueue = s.ctrlQueue[1:]
			if len(s.ctrlQueue) == 0 {
				s.ctrlQueue = nil
			}
			typ = websocket.MessageText
		} else {
			msg = s.dataQueue[0]
			s.dataQueue = s.dataQueue[1:]
			if len(s.dataQueue) == 0 {
				s.dataQueue = nil
			}
			typ = websocket.MessageBinary
		}
		s.writeMu.Unlock()

		if err := s.ws.Write(s.ctx, typ, msg); err != nil {
			s.finish(sessionResult{kind: sessionEndRetry, err: "向中继发送数据失败: " + err.Error(), attached: s.attached.Load()})
			return
		}
		if typ == websocket.MessageBinary {
			s.writeMu.Lock()
			s.queuedBytes -= len(msg)
			if s.queuedBytes < 0 {
				s.queuedBytes = 0
			}
			s.writeCond.Broadcast()
			s.writeMu.Unlock()
		}
	}
}

// sendControl 把 JSON 控制消息加入优先队列（不阻塞读循环）。
func (s *session) sendControl(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	s.writeMu.Lock()
	if !s.writeClosed {
		s.ctrlQueue = append(s.ctrlQueue, b)
		s.writeCond.Signal()
	}
	s.writeMu.Unlock()
}

// sendData 把某个连接的负载拆成 ≤32KiB 的二进制帧发送；队列达到高水位时阻塞调用方（背压）。
func (s *session) sendData(conn uint32, payload []byte) error {
	for off := 0; off < len(payload); off += dataFrameMaxPayload {
		end := off + dataFrameMaxPayload
		if end > len(payload) {
			end = len(payload)
		}
		frame := buildDataFrame(conn, payload[off:end])
		if err := s.enqueueData(frame); err != nil {
			return err
		}
	}
	return nil
}

func (s *session) enqueueData(frame []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	for !s.writeClosed && s.queuedBytes >= outboundHighWaterMark {
		s.writeCond.Wait()
	}
	if s.writeClosed {
		return net.ErrClosed
	}
	s.dataQueue = append(s.dataQueue, frame)
	s.queuedBytes += len(frame)
	s.writeCond.Signal()
	return nil
}

// ---- 控制消息处理 ----

func (s *session) handleControl(text string) {
	msg, ok := parseServerControl(text)
	if !ok {
		return
	}
	if !s.attached.Load() {
		switch msg.Type {
		case "attached":
			s.attached.Store(true)
			heartbeat := msg.HeartbeatMS
			if heartbeat < 1000 {
				heartbeat = 1000
			}
			idle := msg.IdleTimeoutMS
			if idle < 5000 {
				idle = 5000
			}
			if s.hooks.onAttached != nil {
				s.hooks.onAttached(msg.Session)
			}
			go s.heartbeatLoop(time.Duration(heartbeat)*time.Millisecond, time.Duration(idle)*time.Millisecond)
		case "attach_error":
			s.handleAttachError(msg.Code)
		}
		return
	}

	switch msg.Type {
	case "open":
		s.openChannel(msg.Conn, msg.SNI, msg.Peer)
	case "end":
		if ch := s.channelFor(msg.Conn); ch != nil {
			ch.endInbound()
		}
	case "reset":
		if ch := s.channelFor(msg.Conn); ch != nil {
			ch.destroy()
		}
	case "ping":
		s.sendControl(pongMessage{Type: "pong", TimeSent: msg.TimeSent})
	case "pong":
		// lastReceived 已在读循环更新
	case "drain":
		s.finish(sessionResult{kind: sessionEndRetry, err: "中继正在维护: " + msg.Reason, attached: true})
	}
}

func (s *session) handleAttachError(code string) {
	msg := attachErrorText(code)
	switch code {
	case "bad_token", "cert_not_ready":
		// 协议规定的致命错误：不再重连，交回给上层（需要重置隧道或刷新证书）
		s.finish(sessionResult{kind: sessionEndFatal, err: msg})
	default:
		s.finish(sessionResult{kind: sessionEndRetry, err: msg, attached: false})
	}
}

func attachErrorText(code string) string {
	switch code {
	case "bad_token":
		return "隧道凭据无效（bad_token），请重置隧道后重试"
	case "cert_not_ready":
		return "隧道证书尚未就绪（cert_not_ready），请稍后重试或重置隧道"
	case "route_conflict":
		return "隧道路由被其它客户端占用（route_conflict）"
	case "too_many_routes":
		return "隧道路由数量超限（too_many_routes）"
	default:
		return "中继拒绝连接: " + code
	}
}

func (s *session) channelFor(conn uint32) *channel {
	s.channelsMu.Lock()
	defer s.channelsMu.Unlock()
	return s.channels[conn]
}

func (s *session) openChannel(conn uint32, sni, peer string) {
	route := RouteForSNI(sni, s.identity.Hostname)
	if route == "" || route != s.route {
		s.sendControl(resetMessage{Type: "reset", Conn: conn, Code: "unknown_route"})
		return
	}
	s.channelsMu.Lock()
	if len(s.channels) >= bridgeMaxConns {
		s.channelsMu.Unlock()
		s.sendControl(resetMessage{Type: "reset", Conn: conn, Code: "too_many_connections"})
		return
	}
	bundle := (*certBundle)(nil)
	if s.certProvider != nil {
		bundle = s.certProvider()
	}
	if bundle == nil || bundle.conf == nil {
		s.channelsMu.Unlock()
		s.sendControl(resetMessage{Type: "reset", Conn: conn, Code: "upstream_io_error"})
		return
	}
	ch := newChannel(s, conn, route, sni, peer, bundle.conf)
	s.channels[conn] = ch
	count := len(s.channels)
	s.channelsMu.Unlock()
	if s.hooks.onConnCount != nil {
		s.hooks.onConnCount(count)
	}
	go ch.run()
}

// channelClosed 由 channel 在完全结束时回调，用于移除登记并更新连接数。
func (s *session) channelClosed(ch *channel) {
	s.channelsMu.Lock()
	if s.channels[ch.conn] == ch {
		delete(s.channels, ch.conn)
		n := len(s.channels)
		s.channelsMu.Unlock()
		if s.hooks.onConnCount != nil {
			s.hooks.onConnCount(n)
		}
		return
	}
	s.channelsMu.Unlock()
}

func (s *session) heartbeatLoop(heartbeat, idle time.Duration) {
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			last := time.UnixMilli(s.lastReceived.Load())
			if time.Since(last) > idle {
				s.finish(sessionResult{kind: sessionEndRetry, err: "中继心跳超时", attached: true})
				return
			}
			s.sendControl(pingMessage{Type: "ping", TimeSent: time.Now().UnixMilli()})
		}
	}
}
