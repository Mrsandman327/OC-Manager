package web

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"oc-manager/model"
	"oc-manager/service/filebrowser"
	"oc-manager/service/opencode"
)

type FrontendWebBridge interface {
	GetProjectTree(string) string
	OpenCodeAPI(string, string, string) model.APIResult
	StartOpenCodeEvents() model.APIResult
	StopOpenCodeEvents() model.APIResult
	StartOpenCodeWeb(int, string, string, model.ProxyConfig) model.WebResult
	GetWebStatus(string, int) model.WebResult
	StopOpenCodeWeb() model.WebResult
	AppCall(string, []json.RawMessage) (interface{}, error)
}

type frontendWebSession struct {
	server *http.Server
}

var (
	frontendWebMu    sync.Mutex
	frontendCurrent  *frontendWebSession
	frontendLastHost = "0.0.0.0"
	frontendLastPort = 8081
	// sseHeartbeatInterval 是 SSE 事件流的心跳间隔。
	// 取 15 秒：远低于常见浏览器/反向代理/TCP keepalive 的空闲超时门槛(通常 30~120 秒)，
	// 又足够稀疏，不会给空闲连接带来明显流量负担。定义为变量便于测试缩短间隔。
	sseHeartbeatInterval = 15 * time.Second
)

func StartFrontendWebServer(frontendFS fs.FS, bridge FrontendWebBridge, port int, hostname string, password string) model.WebResult {
	hostname = stripListenBrackets(hostname)
	if port < 0 {
		port = 0
	}

	frontendWebMu.Lock()
	if frontendCurrent != nil {
		// 已在运行：返回当前地址与当前访问密码（便于桌面端刷新显示，不重置会话）
		lastHost, lastPort := frontendLastHost, frontendLastPort
		frontendWebMu.Unlock()
		// URL 每次动态计算（监听 0.0.0.0 时网络变化后可拿到当前可用 IP）
		result := model.WebResult{Running: true, Success: true, URL: frontendWebAccessURL(lastHost, lastPort), Health: "在线", Password: currentWebPassword()}
		return result
	}
	// 空监听地址回退到上次使用的地址：在锁内读取，避免与其他 goroutine 的写入竞争
	if hostname == "" {
		hostname = frontendLastHost
	}
	frontendWebMu.Unlock()

	// 启动前探测监听地址是否可用：用户填写的具体 IP 不是本机地址时直接报错，
	// 不自动修改用户配置，也不自动扩大监听范围（改为 0.0.0.0 需用户自己确认）。
	if err := validateFrontendListenHost(hostname); err != nil {
		return model.WebResult{Error: err.Error()}
	}

	handler := newFrontendWebHandler(frontendFS, bridge)
	// net.JoinHostPort 自动为 IPv6 字面量加方括号（如 :: → [::]:port），
	// 避免 fmt.Sprintf("%s:%d", "::", port) 生成非法的 ":::port"。
	addr := net.JoinHostPort(hostname, strconv.Itoa(port))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return model.WebResult{Error: fmt.Sprintf("启动页面 Web 服务失败: %v", err)}
	}
	// 监听成功后初始化鉴权：密码为空则自动生成；同时清空旧会话，要求所有设备重新登录。
	actualPassword, authErr := startWebAuth(password)
	if authErr != nil {
		_ = listener.Close()
		return model.WebResult{Error: fmt.Sprintf("初始化 Web 服务访问密码失败: %v", authErr)}
	}
	actualPort := listener.Addr().(*net.TCPAddr).Port
	// 监听仍用传入的 hostname（可为 0.0.0.0）；展示/访问 URL 用当前可用 IP 构造
	url := frontendWebAccessURL(hostname, actualPort)
	server := &http.Server{Handler: handler}
	sess := &frontendWebSession{server: server}

	frontendWebMu.Lock()
	frontendCurrent = sess
	frontendLastHost = hostname
	frontendLastPort = actualPort
	frontendWebMu.Unlock()

	go func() {
		_ = server.Serve(listener)
		frontendWebMu.Lock()
		if frontendCurrent == sess {
			frontendCurrent = nil
		}
		frontendWebMu.Unlock()
	}()

	return model.WebResult{Running: true, Success: true, URL: url, Health: "在线", Password: actualPassword}
}

// FrontendWebListen 返回当前运行中的页面 Web 服务监听地址与端口。
func FrontendWebListen() (host string, port int, running bool) {
	frontendWebMu.Lock()
	defer frontendWebMu.Unlock()
	if frontendCurrent == nil {
		return "", 0, false
	}
	return frontendLastHost, frontendLastPort, true
}

// FrontendWebRunning 返回页面 Web 服务当前是否正在运行（桌面端用于判断能否修改配置/密码）。
func FrontendWebRunning() bool {
	frontendWebMu.Lock()
	defer frontendWebMu.Unlock()
	return frontendCurrent != nil
}

func StopFrontendWebServer() model.WebResult {
	frontendWebMu.Lock()
	sess := frontendCurrent
	frontendCurrent = nil
	lastHost, lastPort := frontendLastHost, frontendLastPort
	frontendWebMu.Unlock()
	// 停止服务后清空所有登录会话，下次启动需要重新输入密码
	stopWebAuth()
	if sess == nil {
		return model.WebResult{Success: true, URL: frontendWebAccessURL(lastHost, lastPort), Health: "离线"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := sess.server.Shutdown(ctx); err != nil {
		return model.WebResult{Error: fmt.Sprintf("停止页面 Web 服务失败: %v", err), URL: frontendWebAccessURL(lastHost, lastPort)}
	}
	return model.WebResult{Success: true, URL: frontendWebAccessURL(lastHost, lastPort), Health: "离线"}
}

func FrontendWebStatus(hostname string, port int) model.WebResult {
	frontendWebMu.Lock()
	if frontendCurrent != nil {
		lastHost, lastPort := frontendLastHost, frontendLastPort
		frontendWebMu.Unlock()
		return model.WebResult{Running: true, Success: true, URL: frontendWebAccessURL(lastHost, lastPort), Health: "在线"}
	}
	lastHost, lastPort := frontendLastHost, frontendLastPort
	frontendWebMu.Unlock()
	if hostname == "" {
		hostname = lastHost
	}
	if port <= 0 {
		port = lastPort
	}
	return model.WebResult{URL: frontendWebAccessURL(hostname, port), Health: "离线"}
}

// stripListenBrackets 去掉 IPv6 字面量两端的方括号并去空白（统一内部保存/校验/拼地址用的 host 形式）。
func stripListenBrackets(host string) string {
	h := strings.TrimSpace(host)
	if len(h) >= 2 && strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = strings.TrimSpace(h[1 : len(h)-1])
	}
	return h
}

// isWildcardListenHost 判断监听地址是否为通配地址（监听所有网卡）。
func isWildcardListenHost(host string) bool {
	h := strings.ToLower(stripListenBrackets(host))
	return h == "" || h == "0.0.0.0" || h == "::"
}

// frontendWebAccessURL 构造展示/访问用 URL：监听通配地址（0.0.0.0/::）时用当前可用的
// 局域网 IPv4 替换（探测不到回退 127.0.0.1），避免把不可访问的 http://0.0.0.0:port 展示给用户。
func frontendWebAccessURL(host string, port int) string {
	displayHost := stripListenBrackets(host)
	if isWildcardListenHost(displayHost) {
		displayHost = GetLanIPv4()
		// 探测失败/返回空或通配地址时回退本机回环，绝不展示 0.0.0.0
		if isWildcardListenHost(displayHost) {
			displayHost = "127.0.0.1"
		}
	}
	// IPv6 字面量（含冒号）拼 URL 需要方括号，否则 http://::1:8081 不是合法链接
	if strings.Contains(displayHost, ":") {
		displayHost = "[" + displayHost + "]"
	}
	return fmt.Sprintf("http://%s:%d", displayHost, port)
}

// validateFrontendListenHost 校验用户填写的监听地址是否可在本机使用：
// 通配地址（""/0.0.0.0/::/[::]）、localhost、回环地址或本机任一已启用网卡地址视为可用；
// 其它 IP 字面量若不是本机地址则返回错误；主机名等非 IP 字面量交给 net.Listen 解析/绑定。
func validateFrontendListenHost(host string) error {
	h := stripListenBrackets(host)
	if isWildcardListenHost(h) || strings.EqualFold(h, "localhost") {
		return nil
	}
	ip := net.ParseIP(h)
	if ip == nil {
		return nil
	}
	if ip.IsLoopback() {
		return nil
	}
	if isLocalInterfaceIP(ip) {
		return nil
	}
	return fmt.Errorf("监听地址 %s 当前不可用（不是本机 IP），请改为 0.0.0.0 或本机可用 IP", host)
}

// isLocalInterfaceIP 判断 ip 是否属于本机任一已启用网卡的地址。
func isLocalInterfaceIP(ip net.IP) bool {
	ifaces, err := net.Interfaces()
	if err != nil {
		// 无法枚举网卡时保守放行，交由 net.Listen 做最终判断（避免误拒本机合法 IP）
		return true
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var candidate net.IP
			switch v := a.(type) {
			case *net.IPNet:
				candidate = v.IP
			case *net.IPAddr:
				candidate = v.IP
			}
			if candidate != nil && candidate.Equal(ip) {
				return true
			}
		}
	}
	return false
}

// GetLanIPv4 返回本机用于对外通信的局域网 IPv4 地址（供 Web 服务监听地址默认值与手机扫码访问使用）。
// 策略：
//  1. 优先用「默认路由出口法」探测：系统实际对外通信使用的本机 IP，
//     可自动排除 VMware / Hyper-V / WSL / 热点等虚拟网卡的干扰；
//  2. 若失败（如无默认路由），回退为遍历网卡取第一个私有网段 IPv4。
//
// 找不到时返回空字符串。
func GetLanIPv4() string {
	if ip := defaultRouteIPv4(); ip != "" {
		return ip
	}
	return firstPrivateIPv4()
}

// defaultRouteIPv4 通过 UDP Dial 探测默认路由对应的本机 IPv4。
// UDP 的 "connect" 不会真正发出数据包，仅让系统按路由表选择一个源地址，
// 因此不会产生任何网络流量，也不依赖目标地址可达。
func defaultRouteIPv4() string {
	conn, err := net.Dial("udp4", "223.5.5.5:80")
	if err != nil {
		return ""
	}
	defer conn.Close()
	if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		ip := addr.IP.To4()
		// 排除回环、未指定地址（0.0.0.0）与链路本地地址，避免把不可访问地址当成本机 IP 展示
		if ip != nil && !ip.IsLoopback() && !ip.IsUnspecified() && !ip.IsLinkLocalUnicast() {
			return ip.String()
		}
	}
	return ""
}

// firstPrivateIPv4 遍历网卡返回第一个私有网段 IPv4（回退策略）。
// 注意：接口遍历顺序不保证稳定，多虚拟网卡机器上可能取到虚拟地址，故仅作兜底。
func firstPrivateIPv4() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		// 跳过未启用（down）和回环接口，避免取到无效地址。
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipnet.IP.To4()
			// 仅接受私有网段 IPv4（10.x / 172.16-31.x / 192.168.x）。
			if ip == nil || !ip.IsPrivate() {
				continue
			}
			return ip.String()
		}
	}
	return ""
}

type frontendWebHandler struct {
	bridge FrontendWebBridge
	fs     fs.FS
}

func newFrontendWebHandler(frontendFS fs.FS, bridge FrontendWebBridge) http.Handler {
	h := &frontendWebHandler{bridge: bridge, fs: frontendFS}
	mux := http.NewServeMux()
	// 鉴权接口：登录页需要访问，不能要求已登录
	mux.HandleFunc("/api/auth/status", handleAuthStatus)
	mux.HandleFunc("/api/auth/login", handleAuthLogin)
	mux.HandleFunc("/api/auth/logout", handleAuthLogout)
	// 业务接口：必须已登录（会话 Cookie 校验通过）
	mux.HandleFunc("/api/app-call", requireAuth(h.handleAppCall))
	mux.HandleFunc("/events", requireAuth(h.handleEvents))
	// 原始文件读取：支持 Range，供视频/音频预览边下边播（同样要求已登录）。
	mux.HandleFunc("/files/raw", requireAuth(filebrowser.ServeRawFile))
	// 页面与静态资源无需登录：前端加载后再显示登录界面并拦截业务请求
	mux.Handle("/", newStaticFileHandler(frontendFS))
	// 静态资源与 JSON 响应走 gzip：远程访问经中继转发时显著减少传输字节
	return gzipMiddleware(mux)
}

// newStaticFileHandler 包装静态文件服务并附带缓存头：
//   - index.html 每次校验（no-cache），避免应用更新后仍用旧入口页
//   - 其它静态资源（JS/CSS/字体/预览库等）缓存 1 小时，二次打开页面不再重复走中继下载
func newStaticFileHandler(frontendFS fs.FS) http.Handler {
	fileServer := http.FileServer(http.FS(frontendFS))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cacheControl := "public, max-age=600"
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			cacheControl = "no-cache"
		}
		fileServer.ServeHTTP(&cacheHeaderWriter{ResponseWriter: w, cacheControl: cacheControl}, r)
	})
}

// cacheHeaderWriter 只对成功响应/304 写入 Cache-Control，404 等错误响应不缓存。
type cacheHeaderWriter struct {
	http.ResponseWriter
	cacheControl string
	wroteHeader  bool
}

func (w *cacheHeaderWriter) WriteHeader(status int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		if (status >= 200 && status < 300) || status == http.StatusNotModified {
			w.Header().Set("Cache-Control", w.cacheControl)
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *cacheHeaderWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *cacheHeaderWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// gzipWriter 对可压缩的响应做 gzip 压缩，按 Content-Type 决定是否压缩。
type gzipWriter struct {
	http.ResponseWriter
	wroteHeader bool
	compress    bool
	gz          *gzip.Writer
}

func isCompressibleContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if i := strings.Index(ct, ";"); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	switch ct {
	case "text/html", "text/css", "text/plain", "text/javascript", "text/xml",
		"application/javascript", "application/x-javascript", "application/json",
		"application/xml", "image/svg+xml", "application/xhtml+xml":
		return true
	}
	return strings.HasPrefix(ct, "text/")
}

func (w *gzipWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	ct := w.Header().Get("Content-Type")
	// 206 部分响应（Range）、204/304 无实体响应不压缩；已有 Content-Encoding 也不重复压缩
	if status >= 200 && status != http.StatusNoContent && status != http.StatusNotModified && status != http.StatusPartialContent &&
		w.Header().Get("Content-Encoding") == "" && isCompressibleContentType(ct) {
		w.compress = true
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Del("Content-Length")
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *gzipWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", http.DetectContentType(p))
		}
		w.WriteHeader(http.StatusOK)
	}
	if w.compress {
		if w.gz == nil {
			w.gz = gzip.NewWriter(w.ResponseWriter)
		}
		return w.gz.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *gzipWriter) Flush() {
	if w.gz != nil {
		_ = w.gz.Flush()
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *gzipWriter) Close() error {
	if w.gz != nil {
		err := w.gz.Close()
		w.gz = nil
		return err
	}
	return nil
}

// Unwrap 让 http.ResponseController 等能访问底层 ResponseWriter。
func (w *gzipWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// gzipMiddleware 对静态资源与 JSON 响应做 gzip 压缩。
// SSE（/events）、原始文件读取（/files/raw）、Range/HEAD 请求不压缩，避免破坏流式与断点续传。
func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/events" || strings.HasPrefix(r.URL.Path, "/files/raw") ||
			r.Method == http.MethodHead || r.Header.Get("Range") != "" {
			next.ServeHTTP(w, r)
			return
		}
		// 对可能压缩的响应统一声明 Vary，确保压缩/未压缩版本不会混用缓存
		w.Header().Add("Vary", "Accept-Encoding")
		if !strings.Contains(strings.ToLower(r.Header.Get("Accept-Encoding")), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipWriter{ResponseWriter: w}
		defer gw.Close()
		next.ServeHTTP(gw, r)
	})
}

// webForbiddenMethods 是 Web 端（浏览器/手机页面）禁止调用的后端方法。
// 这些方法用于配置页面 Web 服务本身（启停、状态、访问密码），只允许桌面端通过 Wails 绑定操作；
// 否则浏览器端直接构造 /api/app-call 请求就能停掉服务或改密码，把自己锁在外面。
var webForbiddenMethods = map[string]bool{
	"StartFrontendWeb":       true,
	"StopFrontendWeb":        true,
	"GetFrontendWebStatus":   true,
	"SetFrontendWebPassword": true,
	"StartRemoteAccess":      true,
	"StopRemoteAccess":       true,
	"GetRemoteAccessStatus":  true,
	"ResetRemoteAccess":      true,
}

func (h *frontendWebHandler) handleAppCall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var payload struct {
		Method string            `json:"method"`
		Args   []json.RawMessage `json:"args"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, fmt.Sprintf("bad request: %v", err), http.StatusBadRequest)
		return
	}
	// WorkspaceCall 是前端统一调用入口：Web 端需要解开内层方法名再套用禁用列表，
	// 否则浏览器可以直接构造外层方法名绕过「仅桌面端可操作 Web 服务/远程访问」的限制。
	checkMethod := payload.Method
	checkArgs := payload.Args
	for depth := 0; checkMethod == "WorkspaceCall"; depth++ {
		if depth > 4 || len(checkArgs) < 3 {
			authWriteJSON(w, http.StatusBadRequest, map[string]string{"error": "参数格式错误"})
			return
		}
		var innerMethod string
		if err := json.Unmarshal(checkArgs[1], &innerMethod); err != nil || innerMethod == "" {
			authWriteJSON(w, http.StatusBadRequest, map[string]string{"error": "参数格式错误"})
			return
		}
		if innerMethod != "WorkspaceCall" {
			checkMethod = innerMethod
			break
		}
		// 嵌套 WorkspaceCall：第三个参数是内部方法的 JSON 参数数组字符串，需解开后继续检查
		var argsJSON string
		if err := json.Unmarshal(checkArgs[2], &argsJSON); err != nil {
			authWriteJSON(w, http.StatusBadRequest, map[string]string{"error": "参数格式错误"})
			return
		}
		var innerArgs []json.RawMessage
		if err := json.Unmarshal([]byte(argsJSON), &innerArgs); err != nil {
			authWriteJSON(w, http.StatusBadRequest, map[string]string{"error": "参数格式错误"})
			return
		}
		checkMethod = innerMethod
		checkArgs = innerArgs
	}
	// Web 端禁止配置页面 Web 服务本身（启停/状态/密码），只允许桌面端操作
	if webForbiddenMethods[checkMethod] {
		authWriteJSON(w, http.StatusForbidden, map[string]string{"error": "该操作仅支持在桌面端执行"})
		return
	}
	result, err := h.bridge.AppCall(payload.Method, payload.Args)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	_ = json.NewEncoder(w).Encode(result)
}

func (h *frontendWebHandler) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	id, ch := opencode.SubscribeBrowserSSE()
	defer opencode.UnsubscribeBrowserSSE(id)
	_, _ = io.WriteString(w, ": connected\n\n")
	flusher.Flush()
	// 心跳：空闲时没有任何业务事件，连接上零流量会被浏览器/TCP keepalive/中间代理判定超时而切断。
	// 定期发送 SSE 注释行（以冒号开头）作为心跳，浏览器 EventSource 会自动忽略注释，不触发 oc-event。
	ticker := time.NewTicker(sseHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			// 写失败说明连接已经断开，直接退出以释放订阅与 goroutine 资源
			if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case event, ok := <-ch:
			if !ok {
				return
			}
			_, _ = io.WriteString(w, opencode.FormatBrowserSSE(event))
			flusher.Flush()
		}
	}
}
