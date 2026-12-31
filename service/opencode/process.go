// Package service 处理 OpenCode 服务管理、API 代理、SSE 事件流、会话 CRUD、项目树构建和终端启动。
//
// 说明：自 OpenCode v2 起，服务由「用户级共享后台服务（daemon）」托管，通过
// `opencode service` 子命令启停，OC Manager 不再自己 spawn `opencode serve`
// 进程，而是调用 service 命令 + 读取服务注册文件 state/service.json 来连接。
package opencode

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"oc-manager/internal/executil"
	"oc-manager/internal/jsonutil"
	"oc-manager/internal/portable"
	"oc-manager/model"
)

// webSession 记录当前连接的 OpenCode v2 共享服务。
// v2 服务由 `opencode service start` 以 detached 方式托管，OC Manager 只负责
// 调用命令与连接，不持有进程句柄，因此这里不再有 cmd 字段。
type webSession struct {
	port     int
	hostname string
	// password 是 v2 Basic 认证口令，来自服务注册文件 state/service.json。
	password string
}

const (
	defaultHostname = "127.0.0.1"
	// defaultPort 是 OpenCode v2 共享后台服务的默认端口（渠道 latest/dev/beta/next 均为 49374）。
	defaultPort = 49374
)

var (
	WebSess   *webSession
	WebSessMu sync.Mutex
)

// ========== opencode service 命令封装 ==========

// resolveOpencodeBin 返回 ocmanger 要启动的 opencode 可执行文件路径。
// 优先使用程序目录下 tools/opencode.exe（便携模式，与 configs/ 同级），
// 不存在时回退到 PATH 上的 opencode（开发环境、未放置便携版时保持可用）。
func resolveOpencodeBin() string {
	if exeDir := portable.ExeDir(); exeDir != "" {
		toolsDir := filepath.Join(exeDir, "tools")
		// 按平台常见命名依次探测：Windows 为 opencode.exe，类 Unix 为 opencode
		for _, name := range []string{"opencode.exe", "opencode"} {
			candidate := filepath.Join(toolsDir, name)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate
			}
		}
	}
	return "opencode"
}

// 用户自定义环境变量：启动服务时注入 cmd.Env（与便携 XDG 同一位置），
// opencode 服务进程及其加载的插件、拉起的 MCP 子进程都会继承。
// 用互斥锁保护：StartOpenCodeWeb 写入，runOpencodeService 读取。
var (
	userServiceEnvMu sync.Mutex
	userServiceEnv   []model.EnvKV
)

// setUserServiceEnv 记录本次启动要注入的用户自定义环境变量（StartOpenCodeWeb 开头调用）。
func setUserServiceEnv(env []model.EnvKV) {
	userServiceEnvMu.Lock()
	userServiceEnv = append([]model.EnvKV(nil), env...)
	userServiceEnvMu.Unlock()
}

// configuredUserEnv 返回当前要注入的用户自定义环境变量快照。
func configuredUserEnv() []model.EnvKV {
	userServiceEnvMu.Lock()
	defer userServiceEnvMu.Unlock()
	return append([]model.EnvKV(nil), userServiceEnv...)
}

// isValidEnvKey 校验环境变量名：字母或下划线开头，仅含字母、数字、下划线。
func isValidEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_' {
			continue
		}
		if i > 0 && c >= '0' && c <= '9' {
			continue
		}
		return false
	}
	return true
}

// appendUserEnv 把用户自定义环境变量合并到 base 环境之上。
//
// 同名键必须先剔除再追加（Windows 环境变量名不区分大小写，其他平台区分）：
// 环境变量是 KEY=VALUE 数组，同名重复时生效顺序不可靠（Linux getenv 取第一个、
// Windows CreateProcess 行为未定义），必须保证每个键只出现一次。
//
// 非法变量名与保留键会被忽略：代理 4 键由 applyProxyToService 写入服务配置，
// XDG_* 由 portable.ChildEnvFrom 注入，不允许在这里覆盖。
func appendUserEnv(base []string, userEnv []model.EnvKV) []string {
	if len(userEnv) == 0 {
		return base
	}
	reserved := map[string]bool{
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
		"XDG_CONFIG_HOME": true, "XDG_DATA_HOME": true, "XDG_STATE_HOME": true,
		"XDG_CACHE_HOME": true, "XDG_RUNTIME_DIR": true,
	}
	// 仅 Windows 环境变量名不区分大小写；其他平台按原样比较，避免误删系统里的同名异大小写变量
	normKey := func(k string) string {
		if runtime.GOOS == "windows" {
			return strings.ToUpper(k)
		}
		return k
	}
	add := make([]string, 0, len(userEnv))
	drop := make(map[string]bool, len(userEnv))
	for _, kv := range userEnv {
		key := strings.TrimSpace(kv.Key)
		if !isValidEnvKey(key) {
			continue
		}
		if reserved[strings.ToUpper(key)] {
			continue
		}
		drop[normKey(key)] = true
		add = append(add, key+"="+kv.Value)
	}
	if len(add) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(add))
	for _, item := range base {
		k := item
		if i := strings.IndexByte(item, '='); i >= 0 {
			k = item[:i]
		}
		if drop[normKey(k)] {
			continue
		}
		out = append(out, item)
	}
	return append(out, add...)
}

// runOpencodeService 执行 `opencode service <args...>`，返回合并后的输出。
// 可执行文件优先取程序目录下的 tools/opencode.exe（见 resolveOpencodeBin）。
func runOpencodeService(args ...string) (string, error) {
	cmd := exec.Command(resolveOpencodeBin(), append([]string{"service"}, args...)...)
	// 子进程需要便携 XDG 变量，opencode 才会把配置/数据写进 agentdatas；
	// 同时把用户自定义环境变量注入服务进程（runOpencodeService 覆盖 start/stop/set/unset 全部路径）。
	cmd.Env = portable.ChildEnvFrom(appendUserEnv(os.Environ(), configuredUserEnv()))
	executil.SetHideWindow(cmd, true)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// setSession 更新当前会话。
func setSession(hostname string, port int, password string) {
	WebSessMu.Lock()
	WebSess = &webSession{hostname: hostname, port: port, password: password}
	WebSessMu.Unlock()
}

// ensureServiceConfig 保证共享服务配置与期望一致：
// 先读 $XDG_CONFIG_HOME/opencode/service.json，仅在存在差异时执行 service set
// （service set 会停掉正在运行的服务，因此值相同就跳过）。
func ensureServiceConfig(hostname string, port int, password string) error {
	cur := readServiceConfig()
	if cur == nil {
		cur = &serviceConfig{}
	}
	if cur.Hostname != hostname {
		if _, err := runOpencodeService("set", "hostname", hostname); err != nil {
			return fmt.Errorf("设置服务 hostname 失败: %v", err)
		}
	}
	if cur.Port != port {
		if _, err := runOpencodeService("set", "port", strconv.Itoa(port)); err != nil {
			return fmt.Errorf("设置服务端口失败: %v", err)
		}
	}
	if password != "" && cur.Password != password {
		if _, err := runOpencodeService("set", "password", password); err != nil {
			return fmt.Errorf("设置服务口令失败: %v", err)
		}
	}
	return nil
}

// StartOpenCodeWeb 启动 OpenCode v2 共享后台服务。
//
// 流程：
//  1. 若本进程已连接同一地址的服务，直接返回其状态；
//  2. 启动前拦截：机器上已有 opencode 服务在运行（v1 的 serve / v2 的 service，
//     含外部启动与上次残留）→ 一律要求先关闭，避免并存两套服务/两套数据；
//  3. 端口预检：被占用则立即报错（避免 service start 等到 120 秒超时）；
//  4. 与目标配置有差异时，service set hostname/port/password；
//  5. opencode service start；
//  6. 读取注册文件 state/service.json 拿到 url/password 并连接。
//
// 说明：本程序不再自动连接"已经运行的服务"——必须由本程序自己启动（见步骤 2 拦截）。
func StartOpenCodeWeb(port int, hostname string, password string, proxy model.ProxyConfig) model.WebResult {
	// useLocalConfig：调用方未提供启动配置（hostname 为空且 port<=0）时，
	// 优先读取本机保存的完整网络配置（network-config.json：host/port/password/代理/userEnv）；
	// 不存在时回退到 OpenCode 的 service.json（仅 host/port/password）并保留原环境/代理。
	// 远端工作区从其他 OC Manager 转发启动请求时走此路径，避免把调用方本机配置写入当前节点。
	useLocalConfig := hostname == "" && port <= 0
	useStoredConfig := false
	if useLocalConfig {
		if cfg, ok := LoadServiceNetworkConfig(); ok {
			useStoredConfig = true
			hostname = cfg.ServiceHost
			if p, err := strconv.Atoi(cfg.ServicePort); err == nil && p > 0 {
				port = p
			}
			password = cfg.ServicePassword
			proxy = cfg.ProxyConfig()
		} else if cfg := readServiceConfig(); cfg != nil {
			if cfg.Hostname != "" {
				hostname = cfg.Hostname
			}
			if cfg.Port > 0 {
				port = cfg.Port
			}
			if cfg.Password != "" {
				password = cfg.Password
			}
		}
	}
	if hostname == "" {
		hostname = defaultHostname
	}
	if port <= 0 {
		port = defaultPort
	}
	// 记录自定义环境变量：后续 runOpencodeService("start") 等命令会把它们注入
	// 服务进程环境（与便携 XDG 同一位置），插件和 MCP 子进程都能读到。
	// 使用完整网络配置时应用其中的 userEnv/代理；仅回退到旧配置时保留原有环境与代理。
	if !useLocalConfig || useStoredConfig {
		setUserServiceEnv(proxy.UserEnv)
	}

	// 1) 本会话已连接的服务
	WebSessMu.Lock()
	if WebSess != nil {
		h, p, pwd := WebSess.hostname, WebSess.port, WebSess.password
		WebSessMu.Unlock()
		// 使用本机已有配置（远端发起的启动）时，本进程已连接的服务直接视为运行中，
		// 不做地址/端口冲突拦截，避免对端收到「已启动/修改地址前请先停止」的错误。
		if !useLocalConfig && (h != hostname || p != port) {
			return model.WebResult{Error: "OpenCode 服务已启动；修改地址或端口前请先停止服务"}
		}
		health, version, _ := getOpenCodeHealthWithAuth(h, p, pwd)
		// 已连接分支同样保证事件转发存在（幂等），与「成功返回即转发可用」的不变量一致
		_ = StartOpenCodeEvents()
		// 通知所有已连接客户端刷新启停状态（远端工作区与多浏览器端可能由其他端触发）
		BroadcastFrontendEvent("oc-web-status", "started")
		return model.WebResult{Running: true, Success: true, URL: fmt.Sprintf("http://%s:%d", h, p), Health: health, Version: version}
	}
	WebSessMu.Unlock()

	// 2) 启动前拦截：机器上只要存在运行中的 opencode 服务（v1 的 serve / v2 的
	//    service，含外部启动与上次崩溃残留），就要求用户先关闭，不再自动连接。
	if running, desc := findRunningOpencodeService(); running {
		if desc != "" {
			return model.WebResult{Error: "检测到已有 OpenCode 服务正在运行（" + desc + "），请先关闭后再启动"}
		}
		return model.WebResult{Error: "检测到已有 OpenCode 服务正在运行，请先关闭后再启动"}
	}

	// 3) 端口预检：被占用立即报错
	if isPortInUse(hostname, port) {
		return model.WebResult{Error: fmt.Sprintf("端口 %s:%d 已被占用，请更换端口或关闭占用程序", hostname, port)}
	}

	// 4) 配置共享服务（有差异时才 set）
	if err := ensureServiceConfig(hostname, port, password); err != nil {
		return model.WebResult{Error: err.Error()}
	}
	// 代理设置（best effort）：写入服务进程环境变量；使用完整网络配置时应用其代理，
	// 仅回退到旧 service.json 时保留原代理设置
	if !useLocalConfig || useStoredConfig {
		applyProxyToService(proxy)
	}

	// 5) 启动共享服务
	if out, err := runOpencodeService("start"); err != nil {
		msg := out
		if msg == "" {
			msg = err.Error()
		}
		return model.WebResult{Error: "启动 OpenCode 服务失败: " + msg}
	}

	// 6) 读取注册文件连接
	info := readServiceRegistration()
	if info == nil || info.URL == "" {
		return model.WebResult{Error: "服务已启动但未找到注册文件，请稍后重试"}
	}
	h, p := serviceHostPort(info.URL)
	if p == 0 {
		h, p = hostname, port
	}
	health, version, ok := getOpenCodeHealthWithAuth(h, p, info.Password)
	if !ok {
		// 健康检查失败：不写入 WebSess，同时尽量停掉刚拉起的进程，
		// 避免留下无主服务导致后续重试/回滚被「已有 OpenCode 服务正在运行」拦截。
		_ = StopOpenCodeWeb()
		return model.WebResult{Error: "服务已启动但健康检查失败"}
	}
	setSession(h, p, info.Password)
	// 服务启动成功即保证事件转发可用：StopOpenCodeWeb 会停掉转发，
	// 热更新等内部重启路径不一定再走前端 startEventStream()，这里负责恢复（幂等）。
	_ = StartOpenCodeEvents()
	// 通知本机窗口、浏览器及通过远端工作区连接的客户端刷新启停状态
	BroadcastFrontendEvent("oc-web-status", "started")
	return model.WebResult{Running: true, Success: true, URL: fmt.Sprintf("http://%s:%d", h, p), Health: health, Version: version}
}

// applyProxyToService 把代理设置同步到共享服务的环境变量（best effort，不阻断启动）。
//
// 启用与禁用两个方向都必须处理：env 写在服务配置里，服务每次启动都会加载。
// 若只在「启用」时写入而不在「禁用」时清除，关掉代理后旧变量仍会残留，
// 让 opencode 及它启动的所有 MCP 子进程继续去连一个可能不再监听的代理端口
// （表现为 ConnectionRefused），而用户界面上的「代理开关」早已是关闭状态。
//
// 与 ensureServiceConfig 一致：先读当前配置做差异检测再调用 service set/unset，
// 因为这两个命令会停掉正在运行的服务，值已正确就跳过。
func applyProxyToService(proxy model.ProxyConfig) {
	cur := readServiceConfig()
	if cur == nil {
		cur = &serviceConfig{}
	}

	if !proxy.ProxyEnabled {
		// 关闭代理：清除此前可能写入的代理变量（仅在确实存在时调用，避免无谓的服务重启）
		for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY"} {
			if _, exists := cur.Env[key]; exists {
				_, _ = runOpencodeService("unset", "env", key)
			}
		}
		return
	}

	proxyURL := proxy.ProxyURL()
	for _, kv := range [][2]string{
		{"HTTP_PROXY", proxyURL},
		{"HTTPS_PROXY", proxyURL},
		{"ALL_PROXY", proxyURL},
		{"NO_PROXY", buildNoProxy(proxy.NoProxy)},
	} {
		if cur.Env[kv[0]] == kv[1] {
			continue // 值一致则跳过（service set 会重启服务）
		}
		_, _ = runOpencodeService("set", "env", kv[0], kv[1])
	}
}

// buildNoProxy 合并默认排除项与用户自定义项。
// 默认始终包含 localhost 与 127.0.0.1；用户输入按逗号拆分，去空白、去重（大小写不敏感），
// 保留域名后缀（.corp.example）与 CIDR（10.0.0.0/8）原样，交由 opencode 的 HTTP 客户端解释。
func buildNoProxy(extra string) string {
	items := []string{"localhost", "127.0.0.1"}
	seen := map[string]bool{"localhost": true, "127.0.0.1": true}
	for _, raw := range strings.Split(extra, ",") {
		value := strings.TrimSpace(raw)
		if value == "" {
			continue
		}
		key := strings.ToLower(value)
		if seen[key] {
			continue
		}
		seen[key] = true
		items = append(items, value)
	}
	return strings.Join(items, ",")
}

// StopOpenCodeWeb 停止 OpenCode 共享后台服务（真停止并清理注册文件）。
func StopOpenCodeWeb() model.WebResult {
	// 在函数入口快照更新标志：按调用发起时的语义决定是否抑制 stopped 广播，
	// 避免调用返回时更新流程恰好结束并复位标志，导致把更新期间的停服误广播成手动停止。
	suppressStopped := isUpdateApplying()
	// 统一在此广播停止状态：覆盖用户手动停止、更新停服/回滚等所有内部调用路径。
	// 无论停止成功失败都通知，前端收到后会重新查询服务状态进行纠偏。
	// 例外：更新应用流程进行中不广播中间 stopped，由 ApplyUpdate 结束后按最终状态补发，
	// 避免各端把更新重启当成手动停止而清空正在使用的会话/Tab。
	defer func() {
		if !suppressStopped {
			BroadcastFrontendEvent("oc-web-status", "stopped")
		}
	}()
	StopOpenCodeEvents()

	WebSessMu.Lock()
	WebSess = nil
	WebSessMu.Unlock()

	if out, err := runOpencodeService("stop"); err != nil {
		msg := out
		if msg == "" {
			msg = err.Error()
		}
		return model.WebResult{Error: msg}
	}
	return model.WebResult{}
}

// discoverOpenCodeServer 通过读取 V2 服务注册文件（state/service.json）发现运行中的服务，
// 并用 /api/info 严格探活。返回 (hostname, port, password, ok)。
//
// 口令来源优先级：
//  1. 注册文件 state/service.json 的口令（自启动服务的权威来源，由服务自身写入）；
//  2. 用户手填口令 configuredPassword（外部启动 / 无注册文件场景的兜底）：
//     仅当注册文件口令为空或探测失败，且手填口令非空并与注册文件口令不同时，
//     才用手填口令再探测一次。
func discoverOpenCodeServer() (string, int, string, bool) {
	info := readServiceRegistration()
	if info == nil || info.URL == "" {
		return "", 0, "", false
	}
	h, p := serviceHostPort(info.URL)
	if p == 0 {
		return "", 0, "", false
	}
	if probeOpenCodeHealth(h, p, info.Password) {
		return h, p, info.Password, true
	}
	// 注册文件口令不可用：尝试用户手填口令（含注册文件口令为空的场景）
	if pwd := configuredPassword(); pwd != "" && pwd != info.Password && probeOpenCodeHealth(h, p, pwd) {
		return h, p, pwd, true
	}
	return "", 0, "", false
}

// probeOpenCodeHealth 严格探测 /api/info：仅 2xx 视为存活。
// 复用 getOpenCodeHealthWithAuth 的请求与解析逻辑，避免重复实现同一套探测。
// 注意：这里仍要求状态为"在线"（即 2xx）；401"需口令"表示口令不匹配，
// 不能当作可用存活，否则 discoverOpenCodeServer 会跳过手填口令回退。
func probeOpenCodeHealth(hostname string, port int, password string) bool {
	health, _, ok := getOpenCodeHealthWithAuth(hostname, port, password)
	return ok && health == "在线"
}

// GetWebStatus 返回当前服务状态。hostname/port 为前端配置的服务地址。
func GetWebStatus(hostname string, port int) model.WebResult {
	if hostname == "" {
		hostname = defaultHostname
	}
	if port <= 0 {
		port = defaultPort
	}

	WebSessMu.Lock()
	if WebSess != nil {
		h, p, pwd := WebSess.hostname, WebSess.port, WebSess.password
		WebSessMu.Unlock()
		health, version, _ := getOpenCodeHealthWithAuth(h, p, pwd)
		return model.WebResult{Running: true, Success: true, URL: fmt.Sprintf("http://%s:%d", h, p), Health: health, Version: version}
	}
	WebSessMu.Unlock()

	// 自动发现注册文件描述的服务
	if h, p, pwd, ok := discoverOpenCodeServer(); ok {
		setSession(h, p, pwd)
		health, version, _ := getOpenCodeHealthWithAuth(h, p, pwd)
		return model.WebResult{Running: true, Success: true, URL: fmt.Sprintf("http://%s:%d", h, p), Health: health, Version: version}
	}

	return model.WebResult{URL: fmt.Sprintf("http://%s:%d", hostname, port), Health: "离线"}
}

// getWebSession 返回当前会话；未连接时尝试从注册文件自动发现。
func getWebSession() *webSession {
	WebSessMu.Lock()
	sess := WebSess
	WebSessMu.Unlock()
	if sess != nil {
		return sess
	}
	if h, p, pwd, ok := discoverOpenCodeServer(); ok {
		setSession(h, p, pwd)
		return &webSession{hostname: h, port: p, password: pwd}
	}
	return nil
}

// LaunchWindowsTerminal 在外部终端中打开 opencode（v2 命令形态）。
func LaunchWindowsTerminal(mode, webURL, dir string) model.WebResult {
	// 与 runOpencodeService 保持一致：优先使用程序目录下的 tools/opencode.exe
	args := []string{resolveOpencodeBin()}
	if mode == "attach" && webURL != "" {
		// v2 移除了 `attach` 子命令，改用顶层 --server 连接指定服务
		args = append(args, "--server", webURL)
	}
	if dir != "" {
		// v2 目录为位置参数（不再是 --dir）
		args = append(args, dir)
	}

	// v2 服务强制 Basic 认证：终端客户端用 --server 连接时不会自动带口令，
	// 需通过环境变量 OPENCODE_SERVER_PASSWORD 提供（用户名固定 opencode）。
	var env []string
	if info := readServiceRegistration(); info != nil && info.Password != "" {
		env = append(env, "OPENCODE_SERVER_PASSWORD="+info.Password)
	}

	cmd, err := launchTerminal(args, env)
	if err != nil {
		return model.WebResult{Error: err.Error()}
	}
	if err := cmd.Start(); err != nil {
		return model.WebResult{Error: fmt.Sprintf("启动终端失败: %v", err)}
	}
	return model.WebResult{Success: true}
}

// isPortInUse 检查端口是否已被占用（TCP 连接测试）。
func isPortInUse(hostname string, port int) bool {
	addr := net.JoinHostPort(hostname, strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// getOpenCodeHealthWithAuth 探测 v2 的 /api/info 取版本号与存活状态。
// v1 的 /global/health 在 v2 中不存在，v2 未注册的路径会回落到 SPA 首页并
// 返回 200 + text/html，因此必须改用 /api/info 这种真实端点来判定。
func getOpenCodeHealthWithAuth(hostname string, port int, password string) (string, string, bool) {
	client := http.Client{Timeout: 2 * time.Second}
	req, err := http.NewRequest(http.MethodGet, serverInfoURL(hostname, port), nil)
	if err != nil {
		return "离线", "", false
	}
	applyAuth(req, password)
	resp, err := client.Do(req)
	if err != nil {
		return "离线", "", false
	}
	defer resp.Body.Close()

	version := ""
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "异常", "", false
	}
	if len(body) > 0 {
		var payload map[string]interface{}
		if err := json.Unmarshal(body, &payload); err == nil {
			version = jsonutil.String(payload["version"])
			if version == "" {
				version = jsonutil.String(payload["Version"])
			}
		}
	}

	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		// 服务在线但缺口令：提示用户，而不是伪装成"未知"
		return "需口令", version, true
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return "在线", version, true
	case resp.StatusCode < 500:
		return "未知", version, true
	default:
		return "异常", version, false
	}
}

// serverInfoURL 返回 v2 的服务信息端点（v1 为 /global/health，v2 已改为 /api/info）。
func serverInfoURL(hostname string, port int) string {
	return fmt.Sprintf("http://%s:%d/api/info", hostname, port)
}

// serviceHostPort 从注册文件的 url（如 http://127.0.0.1:49374）解析 host 与 port。
func serviceHostPort(rawURL string) (string, int) {
	u := strings.TrimSpace(rawURL)
	for _, prefix := range []string{"http://", "https://"} {
		u = strings.TrimPrefix(u, prefix)
	}
	u = strings.TrimSuffix(u, "/")
	host, portStr, ok := strings.Cut(u, ":")
	if !ok {
		return "", 0
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 {
		return "", 0
	}
	return host, port
}
