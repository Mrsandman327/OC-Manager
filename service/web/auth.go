package web

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 页面 Web 服务鉴权。
//
// 设计要点：
//   - 访问密码由桌面端设置页保存并随每次启动服务传入；为空时由服务端随机生成 16 位密码，
//     随 WebResult.Password 返回给桌面端展示/保存。
//   - 登录成功后签发 HttpOnly 会话 Cookie（进程内存会话表），浏览器/手机之后免输密码。
//   - 服务停止/重启或密码变更时清空全部会话，所有已登录设备需要重新登录。
//   - 登录失败按客户端 IP 限速，避免弱密码被暴力枚举。
//
// 注意：这里的密码只保护 oc-manager 自己提供的页面 Web 服务；桌面 Wails 模式
// 不经过该 HTTP 服务，因此桌面端不受影响。
const (
	webSessionCookieName = "oc_web_session"
	webSessionTTL        = 30 * 24 * time.Hour // 登录会话有效期（与 Cookie MaxAge 一致，到期需重新登录）
	webPasswordLength    = 16                  // 自动生成的访问密码长度
	loginFailWindow      = time.Minute         // 失败计数窗口
	loginFailLimit       = 5                   // 窗口内最多失败次数
	loginLockDuration    = time.Minute         // 超过上限后的锁定时长
	loginMaxBodyBytes    = 4 << 10             // 登录请求体上限，防止超大 body
)

// 自动生成密码使用的字符集：去掉 0/O、1/l/I 等易混淆字符，方便用户抄写/手动输入。
const webPasswordAlphabet = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// loginFailState 记录单个客户端 IP 的登录失败情况。
type loginFailState struct {
	count       int       // 当前窗口内失败次数
	windowStart time.Time // 当前计数窗口开始时间
	lockedUntil time.Time // 锁定期截止时间
}

// authState 页面 Web 服务的鉴权状态（进程内存态）。
type authState struct {
	mu       sync.Mutex
	password string                     // 当前生效的访问密码（空表示尚未启动过服务）
	sessions map[string]time.Time       // 会话 token -> 过期时间
	fails    map[string]*loginFailState // 客户端 IP -> 登录失败记录
}

var webAuth = &authState{
	sessions: make(map[string]time.Time),
	fails:    make(map[string]*loginFailState),
}

// generateWebPassword 用 crypto/rand 生成 16 位随机访问密码。
func generateWebPassword() (string, error) {
	buf := make([]byte, webPasswordLength)
	max := big.NewInt(int64(len(webPasswordAlphabet)))
	for i := range buf {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		buf[i] = webPasswordAlphabet[n.Int64()]
	}
	return string(buf), nil
}

// startWebAuth 在 Web 服务启动时初始化鉴权：
//   - password 非空则使用该密码，为空则随机生成；
//   - 清空旧会话与失败记录（服务重新启动后所有设备需重新登录）。
//
// 返回实际生效的密码。
func startWebAuth(password string) (string, error) {
	pw := strings.TrimSpace(password)
	if pw == "" {
		generated, err := generateWebPassword()
		if err != nil {
			return "", err
		}
		pw = generated
	}
	webAuth.mu.Lock()
	webAuth.password = pw
	webAuth.sessions = make(map[string]time.Time)
	webAuth.fails = make(map[string]*loginFailState)
	webAuth.mu.Unlock()
	return pw, nil
}

// stopWebAuth 在 Web 服务停止时清空会话与失败记录。
// 密码保留，便于“停止 → 启动”期间桌面端仍能显示/沿用同一密码。
func stopWebAuth() {
	webAuth.mu.Lock()
	webAuth.sessions = make(map[string]time.Time)
	webAuth.fails = make(map[string]*loginFailState)
	webAuth.mu.Unlock()
}

// currentWebPassword 返回当前生效的访问密码（仅桌面端通过 Wails 方法/启动结果读取）。
func currentWebPassword() string {
	webAuth.mu.Lock()
	defer webAuth.mu.Unlock()
	return webAuth.password
}

// UpdateFrontendWebPassword 在 Web 服务运行中更新访问密码。
//   - 密码为空：忽略（不允许把运行中的密码清空）；
//   - 密码与当前一致：忽略（不打扰已登录设备，避免打开设置页就把别人踢下线）；
//   - 密码变化：立即生效，并清空全部会话。
func UpdateFrontendWebPassword(password string) {
	pw := strings.TrimSpace(password)
	if pw == "" {
		return
	}
	frontendWebMu.Lock()
	running := frontendCurrent != nil
	frontendWebMu.Unlock()
	if !running {
		return
	}
	webAuth.mu.Lock()
	defer webAuth.mu.Unlock()
	if webAuth.password == pw {
		return
	}
	webAuth.password = pw
	webAuth.sessions = make(map[string]time.Time)
}

// newSessionToken 生成 32 字节随机会话 token（base64url 无填充）。
func newSessionToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// isAuthenticated 校验请求携带的会话 Cookie 是否有效。
// 有效期固定 30 天（与服务端会话表、Cookie MaxAge 一致，不做滑动续期），到期后需重新输入密码。
func isAuthenticated(r *http.Request) bool {
	cookie, err := r.Cookie(webSessionCookieName)
	if err != nil || cookie.Value == "" {
		return false
	}
	now := time.Now()
	webAuth.mu.Lock()
	defer webAuth.mu.Unlock()
	expireAt, ok := webAuth.sessions[cookie.Value]
	if !ok {
		return false
	}
	if !now.Before(expireAt) {
		delete(webAuth.sessions, cookie.Value)
		return false
	}
	return true
}

// requireAuth 中间件：受保护接口要求已登录会话，未登录统一返回 401 JSON。
func requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !isAuthenticated(r) {
			authWriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录或登录已过期"})
			return
		}
		next(w, r)
	}
}

// authWriteJSON 输出 JSON 响应（统一 Content-Type 与状态码）。
func authWriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// setSessionCookie 写入会话 Cookie。
// 不加 Secure：局域网 HTTP 访问也需要 Cookie 生效；走 HTTPS 隧道时浏览器同样会携带。
func setSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     webSessionCookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   int(webSessionTTL / time.Second),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// clearSessionCookie 清除浏览器端的会话 Cookie。
func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     webSessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// clientIPFromRequest 取客户端 IP（登录限速用）；仅按 RemoteAddr 计数，不信任可伪造的转发头。
func clientIPFromRequest(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// loginLockRemaining 返回该 IP 是否处于锁定状态以及剩余锁定时间。
func loginLockRemaining(ip string) (time.Duration, bool) {
	now := time.Now()
	webAuth.mu.Lock()
	defer webAuth.mu.Unlock()
	state := webAuth.fails[ip]
	if state == nil || state.lockedUntil.IsZero() {
		return 0, false
	}
	if now.Before(state.lockedUntil) {
		return state.lockedUntil.Sub(now), true
	}
	return 0, false
}

// recordLoginFailure 记录一次登录失败；窗口内失败达到上限则锁定一段时间。
func recordLoginFailure(ip string) {
	now := time.Now()
	webAuth.mu.Lock()
	defer webAuth.mu.Unlock()
	state := webAuth.fails[ip]
	if state == nil {
		state = &loginFailState{windowStart: now}
		webAuth.fails[ip] = state
	}
	// 锁定已过期时清掉旧状态，避免影响新一轮计数判断
	if !state.lockedUntil.IsZero() && !now.Before(state.lockedUntil) {
		state.lockedUntil = time.Time{}
	}
	if now.Sub(state.windowStart) > loginFailWindow {
		state.count = 0
		state.windowStart = now
	}
	state.count++
	if state.count >= loginFailLimit {
		state.lockedUntil = now.Add(loginLockDuration)
		state.count = 0
		state.windowStart = now
	}
}

// clearLoginFailures 登录成功后清除该 IP 的失败记录。
func clearLoginFailures(ip string) {
	webAuth.mu.Lock()
	delete(webAuth.fails, ip)
	webAuth.mu.Unlock()
}

// handleAuthStatus 返回当前请求的登录状态（登录页用来判断是否需要显示密码输入）。
func handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	authWriteJSON(w, http.StatusOK, map[string]bool{"authenticated": isAuthenticated(r)})
}

// handleAuthLogin 校验访问密码，成功后写入会话 Cookie。
func handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// 只接受 JSON 请求体：挡住跨站页面用 text/plain 表单 POST 猜密码（无需 CORS 预检）
	if ct := strings.ToLower(r.Header.Get("Content-Type")); !strings.HasPrefix(ct, "application/json") {
		authWriteJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "请求格式错误，需要 application/json"})
		return
	}
	ip := clientIPFromRequest(r)
	if remaining, locked := loginLockRemaining(ip); locked {
		w.Header().Set("Retry-After", strconv.Itoa(int(remaining.Seconds())+1))
		authWriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": "密码错误次数过多，请稍后再试"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, loginMaxBodyBytes)
	var payload struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		authWriteJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}

	webAuth.mu.Lock()
	wantPassword := webAuth.password
	webAuth.mu.Unlock()
	if wantPassword == "" || subtle.ConstantTimeCompare([]byte(payload.Password), []byte(wantPassword)) != 1 {
		recordLoginFailure(ip)
		authWriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "访问密码错误"})
		return
	}

	token, err := newSessionToken()
	if err != nil {
		authWriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "创建登录会话失败"})
		return
	}
	clearLoginFailures(ip)
	now := time.Now()
	webAuth.mu.Lock()
	// 顺手清理过期会话，避免长时间运行内存累积
	for key, expireAt := range webAuth.sessions {
		if !now.Before(expireAt) {
			delete(webAuth.sessions, key)
		}
	}
	webAuth.sessions[token] = now.Add(webSessionTTL)
	webAuth.mu.Unlock()

	setSessionCookie(w, token)
	authWriteJSON(w, http.StatusOK, map[string]bool{"success": true})
}

// handleAuthLogout 注销当前会话并清除 Cookie。
func handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if cookie, err := r.Cookie(webSessionCookieName); err == nil && cookie.Value != "" {
		webAuth.mu.Lock()
		delete(webAuth.sessions, cookie.Value)
		webAuth.mu.Unlock()
	}
	clearSessionCookie(w)
	authWriteJSON(w, http.StatusOK, map[string]bool{"success": true})
}
