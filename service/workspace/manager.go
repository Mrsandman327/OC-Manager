package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"oc-manager/model"
)

// 远端工作区连接状态。
const (
	StatusOnline          = "online"
	StatusConnecting      = "connecting"
	StatusUnauthenticated = "unauthenticated"
	StatusOffline         = "offline"
)

const (
	// loginTimeout 是登录远端 Web 服务的超时时间。
	loginTimeout = 20 * time.Second
	// testCallTimeout 是连接测试时调用远端轻量接口的超时时间。
	testCallTimeout = 20 * time.Second
	// reconnectMinBackoff / reconnectMaxBackoff 是远端断线后的退避重连区间。
	reconnectMinBackoff = 2 * time.Second
	reconnectMaxBackoff = 30 * time.Second
)

// Options 是 Manager 的构造选项。
type Options struct {
	// StoreDir 是配置目录；为空时使用默认配置目录。
	StoreDir string
	// SelfAddresses 返回当前本机 OC Manager 自身 Web 服务地址（本地访问 + 远程访问）。
	// 新增/编辑远端工作区时用它拒绝把当前本机 Web 服务添加为远端工作区。
	SelfAddresses func() []string
	// OnEvent 转发远端事件：workspaceID、事件名（如 oc-event）、事件数据。
	OnEvent func(workspaceID, eventName, data string)
	// OnStatus 节点状态变化回调（不含密码）；用于前端实时同步工作区在线/离线/未认证状态。
	OnStatus func(info model.WorkspaceInfo)
	// HTTPClient 供测试注入（可选）。
	HTTPClient *http.Client
}

// node 是一个远端工作区的运行时对象。
type node struct {
	cfg  nodeConfig
	base *http.Client // 测试注入的 HTTP 客户端 Transport 来源

	mu        sync.Mutex
	client    *remoteClient
	status    string
	lastErr   string
	latencyMs int64
	cancel    context.CancelFunc
	done      chan struct{}
	// onStatus 状态变化回调（创建节点时由 Manager 注入，锁外调用避免死锁）
	onStatus func(info model.WorkspaceInfo)
}

// setStatus 更新节点状态；离线/未认证时清空延迟，在线时记录最新延迟。
// 状态/错误/延迟实际变化时，锁外回调 onStatus 供前端实时更新工作区节点状态。
func (n *node) setStatus(status, errText string, latencyMs int64) {
	n.mu.Lock()
	changed := n.status != status || n.lastErr != errText
	n.status = status
	n.lastErr = errText
	if status == StatusOnline {
		if latencyMs > 0 {
			if n.latencyMs != latencyMs {
				changed = true
			}
			n.latencyMs = latencyMs
		}
	} else {
		if n.latencyMs != 0 {
			changed = true
		}
		n.latencyMs = 0
	}
	if !changed || n.onStatus == nil {
		n.mu.Unlock()
		return
	}
	info := n.infoLocked()
	cb := n.onStatus
	n.mu.Unlock()
	cb(info)
}

// info 构造节点对外信息（不含密码）。
func (n *node) info() model.WorkspaceInfo {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.infoLocked()
}

// infoLocked 在已持有 n.mu 时构造节点对外信息（不含密码）。
func (n *node) infoLocked() model.WorkspaceInfo {
	status := n.status
	if status == "" {
		status = StatusOffline
	}
	return model.WorkspaceInfo{
		ID:          n.cfg.ID,
		Name:        n.cfg.Name,
		Type:        "remote",
		URL:         n.cfg.URL,
		HasPassword: n.cfg.Password != "",
		Status:      status,
		Error:       n.lastErr,
		LatencyMs:   n.latencyMs,
	}
}

// emitStatus 将节点状态变化回调给上层（未配置回调时忽略）。
func (m *Manager) emitStatus(info model.WorkspaceInfo) {
	// 管理器关闭后（应用退出/替换管理器）不再回调，避免访问已销毁的 Wails 发射器
	if atomic.LoadInt32(&m.closedFlag) != 0 {
		return
	}
	if m.opts.OnStatus != nil {
		m.opts.OnStatus(info)
	}
}

// Manager 管理所有远端工作区配置与连接。
type Manager struct {
	opts  Options
	store *Store

	// opMu 串行化节点生命周期操作（Add/Update/Remove/Login/Reconnect），
	// 避免同一节点并发 stop/start 事件循环时互相覆盖 cancel/done。
	opMu sync.Mutex

	mu      sync.Mutex
	nodes   map[string]*node
	order   []string
	started bool
	closed  bool
	// closedFlag 是 closed 的原子副本，供状态回调在无锁场景下判断管理器是否已关闭
	closedFlag int32
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
}

// NewManager 创建管理器并加载配置（不主动连接，Start 后再探测）。
func NewManager(opts Options) *Manager {
	m := &Manager{
		opts:  opts,
		store: NewStore(opts.StoreDir),
		nodes: make(map[string]*node),
		ctx:   context.Background(),
	}
	remotes, err := m.store.Load()
	if err != nil {
		log.Printf("[workspace] 读取配置失败: %v", err)
		return m
	}
	for _, cfg := range remotes {
		if cfg.ID == "" || cfg.URL == "" || cfg.ID == localWorkspaceID {
			continue
		}
		m.nodes[cfg.ID] = &node{
			cfg:  cfg,
			base: opts.HTTPClient,
			// 已保存的节点在 Start 后会立即探测；初始记为连接中，避免前端误判为离线
			status:   StatusConnecting,
			onStatus: m.emitStatus,
		}
		m.order = append(m.order, cfg.ID)
	}
	return m
}

// Start 启动管理器：后台探测并订阅所有已配置远端节点的事件流。
func (m *Manager) Start(ctx context.Context) {
	// 与生命周期操作串行化，避免启动遍历与 Update/Remove 同时操作同一节点
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	if m.started || m.closed {
		m.mu.Unlock()
		return
	}
	m.started = true
	m.ctx, m.cancel = context.WithCancel(ctx)
	ids := append([]string(nil), m.order...)
	m.mu.Unlock()
	for _, id := range ids {
		m.mu.Lock()
		n := m.nodes[id]
		m.mu.Unlock()
		if n != nil {
			m.startNodeLoop(n)
		}
	}
}

// Close 停止所有远端连接（应用退出或被替换管理器时调用）。
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	atomic.StoreInt32(&m.closedFlag, 1)
	cancel := m.cancel
	m.cancel = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
}

// ensureStarted 确保管理器在首次使用前已启动（未显式 Start 时使用 Background 上下文）。
func (m *Manager) ensureStarted() {
	m.mu.Lock()
	if m.started || m.closed {
		m.mu.Unlock()
		return
	}
	m.started = true
	m.ctx, m.cancel = context.WithCancel(context.Background())
	m.mu.Unlock()
}

// List 返回工作区列表（本机固定在前，其后按添加顺序返回远端节点）。
func (m *Manager) List() []model.WorkspaceInfo {
	m.mu.Lock()
	nodes := make([]*node, 0, len(m.order))
	for _, id := range m.order {
		if n := m.nodes[id]; n != nil {
			nodes = append(nodes, n)
		}
	}
	m.mu.Unlock()
	out := make([]model.WorkspaceInfo, 0, len(nodes)+1)
	out = append(out, model.WorkspaceInfo{
		ID:     localWorkspaceID,
		Name:   localWorkspaceName,
		Type:   "local",
		Status: StatusOnline,
	})
	for _, n := range nodes {
		out = append(out, n.info())
	}
	return out
}

// Test 测试远端地址与访问密码是否可用（不保存配置）。
func (m *Manager) Test(ctx context.Context, input model.RemoteWorkspaceInput) model.WorkspaceTestResult {
	normalized, err := m.validateInput(input, false)
	if err != nil {
		return model.WorkspaceTestResult{OK: false, Message: err.Error(), Status: StatusOffline}
	}
	return m.testLogin(ctx, normalized, input.Password)
}

// Add 新增远端工作区：校验地址（不能是本机 Web 服务地址）并测试登录成功后保存。
func (m *Manager) Add(ctx context.Context, input model.RemoteWorkspaceInput) (model.WorkspaceInfo, error) {
	normalized, err := m.validateInput(input, true)
	if err != nil {
		return model.WorkspaceInfo{}, err
	}
	res := m.testLogin(ctx, normalized, input.Password)
	if !res.OK {
		return model.WorkspaceInfo{}, errors.New(res.Message)
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.ensureStarted()
	cfg := nodeConfig{
		ID:       newNodeID(),
		Name:     strings.TrimSpace(input.Name),
		URL:      normalized,
		Password: input.Password,
	}
	n := &node{cfg: cfg, base: m.opts.HTTPClient, status: StatusConnecting, onStatus: m.emitStatus}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return model.WorkspaceInfo{}, errors.New("工作区管理器已关闭")
	}
	remotes := m.snapshotRemotesAppendingLocked(cfg)
	m.mu.Unlock()
	// 先写盘成功再提交内存，避免写盘失败留下半状态
	if err := m.store.Save(remotes); err != nil {
		return model.WorkspaceInfo{}, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return model.WorkspaceInfo{}, errors.New("工作区管理器已关闭")
	}
	m.nodes[cfg.ID] = n
	m.order = append(m.order, cfg.ID)
	m.mu.Unlock()
	n.setStatus(StatusOnline, "", res.LatencyMs)
	m.startNodeLoop(n)
	return n.info(), nil
}

// Update 编辑远端工作区；密码留空时沿用原密码。
func (m *Manager) Update(ctx context.Context, id string, input model.RemoteWorkspaceInput) (model.WorkspaceInfo, error) {
	n := m.getNode(id)
	if n == nil {
		return model.WorkspaceInfo{}, errors.New("远端工作区不存在")
	}
	n.mu.Lock()
	old := n.cfg
	n.mu.Unlock()
	if strings.TrimSpace(input.Name) == "" {
		return model.WorkspaceInfo{}, errors.New("工作区名称不能为空")
	}
	normalized, err := normalizeRemoteURL(input.URL)
	if err != nil {
		return model.WorkspaceInfo{}, err
	}
	if m.isSelfAddress(normalized) {
		return model.WorkspaceInfo{}, errors.New("不能添加当前本机 Web 服务的本地访问地址或远程访问地址，请填写其他 OC 的访问地址")
	}
	password := input.Password
	if password == "" {
		password = old.Password
	}
	if strings.TrimSpace(password) == "" {
		return model.WorkspaceInfo{}, errors.New("访问密码不能为空")
	}
	res := m.testLogin(ctx, normalized, password)
	if !res.OK {
		return model.WorkspaceInfo{}, errors.New(res.Message)
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	if m.nodes[id] != n || m.closed {
		m.mu.Unlock()
		return model.WorkspaceInfo{}, errors.New("远端工作区不存在")
	}
	newCfg := nodeConfig{ID: id, Name: strings.TrimSpace(input.Name), URL: normalized, Password: password}
	remotes := m.snapshotRemotesReplacingLocked(id, newCfg)
	m.mu.Unlock()
	// 先持久化成功再提交内存并重启事件循环，避免写盘失败导致配置与运行状态不一致
	if err := m.store.Save(remotes); err != nil {
		return model.WorkspaceInfo{}, err
	}
	m.stopNodeLoop(n)
	m.mu.Lock()
	if m.nodes[id] != n {
		m.mu.Unlock()
		return model.WorkspaceInfo{}, errors.New("远端工作区不存在")
	}
	n.mu.Lock()
	n.cfg = newCfg
	n.client = nil
	n.mu.Unlock()
	m.mu.Unlock()
	n.setStatus(StatusOnline, "", res.LatencyMs)
	m.startNodeLoop(n)
	return n.info(), nil
}

// Remove 删除远端工作区配置并停止其连接。
func (m *Manager) Remove(id string) error {
	n := m.getNode(id)
	if n == nil {
		return errors.New("远端工作区不存在")
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	if m.nodes[id] != n {
		m.mu.Unlock()
		return errors.New("远端工作区不存在")
	}
	remotes := m.snapshotRemotesExcludingLocked(id)
	m.mu.Unlock()
	// 先写盘成功再删除内存节点并停止连接，避免写盘失败却已从列表消失
	if err := m.store.Save(remotes); err != nil {
		return err
	}
	m.stopNodeLoop(n)
	m.mu.Lock()
	if m.nodes[id] == n {
		delete(m.nodes, id)
		m.removeOrderLocked(id)
	}
	m.mu.Unlock()
	return nil
}

// Login 更新指定远端节点的访问密码并重新登录（用于会话失效后重新输入密码）。
func (m *Manager) Login(ctx context.Context, id, password string) (model.WorkspaceInfo, error) {
	n := m.getNode(id)
	if n == nil {
		return model.WorkspaceInfo{}, errors.New("远端工作区不存在")
	}
	if strings.TrimSpace(password) == "" {
		return model.WorkspaceInfo{}, errors.New("访问密码不能为空")
	}
	n.mu.Lock()
	urlStr := n.cfg.URL
	n.mu.Unlock()
	res := m.testLogin(ctx, urlStr, password)
	if !res.OK {
		return model.WorkspaceInfo{}, errors.New(res.Message)
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	if m.nodes[id] != n || m.closed {
		m.mu.Unlock()
		return model.WorkspaceInfo{}, errors.New("远端工作区不存在")
	}
	n.mu.Lock()
	newCfg := n.cfg
	newCfg.Password = password
	n.mu.Unlock()
	remotes := m.snapshotRemotesReplacingLocked(id, newCfg)
	m.mu.Unlock()
	if err := m.store.Save(remotes); err != nil {
		return model.WorkspaceInfo{}, err
	}
	m.stopNodeLoop(n)
	m.mu.Lock()
	if m.nodes[id] != n {
		m.mu.Unlock()
		return model.WorkspaceInfo{}, errors.New("远端工作区不存在")
	}
	n.mu.Lock()
	n.cfg.Password = password
	n.client = nil
	n.mu.Unlock()
	m.mu.Unlock()
	m.ensureStarted()
	n.setStatus(StatusOnline, "", res.LatencyMs)
	m.startNodeLoop(n)
	return n.info(), nil
}

// Reconnect 重新连接指定远端节点（沿用已保存的访问密码）。
func (m *Manager) Reconnect(ctx context.Context, id string) (model.WorkspaceInfo, error) {
	n := m.getNode(id)
	if n == nil {
		return model.WorkspaceInfo{}, errors.New("远端工作区不存在")
	}
	n.mu.Lock()
	urlStr := n.cfg.URL
	password := n.cfg.Password
	n.mu.Unlock()
	if strings.TrimSpace(password) == "" {
		return model.WorkspaceInfo{}, errors.New("缺少访问密码，请重新登录")
	}
	res := m.testLogin(ctx, urlStr, password)
	if !res.OK {
		return model.WorkspaceInfo{}, errors.New(res.Message)
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	if m.nodes[id] != n || m.closed {
		m.mu.Unlock()
		return model.WorkspaceInfo{}, errors.New("远端工作区不存在")
	}
	m.mu.Unlock()
	m.stopNodeLoop(n)
	m.mu.Lock()
	n.mu.Lock()
	n.client = nil
	n.mu.Unlock()
	m.mu.Unlock()
	m.ensureStarted()
	n.setStatus(StatusOnline, "", res.LatencyMs)
	m.startNodeLoop(n)
	return n.info(), nil
}

// Call 通过工作区路由一次接口调用（由 App.WorkspaceCall 调用；本机工作区不经过这里）。
func (m *Manager) Call(ctx context.Context, workspaceID, method string, args []json.RawMessage) (interface{}, error) {
	n := m.getNode(workspaceID)
	if n == nil {
		return nil, fmt.Errorf("工作区不存在: %s", workspaceID)
	}
	if strings.TrimSpace(method) == "" {
		return nil, errors.New("调用方法不能为空")
	}
	n.mu.Lock()
	client := n.client
	cfg := n.cfg
	base := n.base
	n.mu.Unlock()
	if client == nil {
		c, err := m.dialAndLogin(ctx, cfg.URL, cfg.Password, base)
		if err != nil {
			m.recordCallError(n, err)
			return nil, callErrorText(err)
		}
		n.mu.Lock()
		n.client = c
		n.mu.Unlock()
		n.setStatus(StatusOnline, "", 0)
		client = c
	}
	out, err := client.call(ctx, method, args)
	if errors.Is(err, ErrUnauthorized) {
		// 远端会话过期：用已保存的密码自动重新登录一次后重试
		c, lerr := m.dialAndLogin(ctx, cfg.URL, cfg.Password, base)
		if lerr != nil {
			m.recordCallError(n, lerr)
			return nil, errors.New("远端工作区需要重新登录")
		}
		n.mu.Lock()
		n.client = c
		n.mu.Unlock()
		out, err = c.call(ctx, method, args)
	}
	if err != nil {
		m.recordCallError(n, err)
		return nil, err
	}
	n.mu.Lock()
	wasNotOnline := n.status != StatusOnline
	n.mu.Unlock()
	if wasNotOnline {
		n.setStatus(StatusOnline, "", 0)
	}
	return out, nil
}

// validateInput 校验新增/编辑远端工作区的输入；requireName 为 true 时校验名称非空。
func (m *Manager) validateInput(input model.RemoteWorkspaceInput, requireName bool) (string, error) {
	if requireName && strings.TrimSpace(input.Name) == "" {
		return "", errors.New("工作区名称不能为空")
	}
	normalized, err := normalizeRemoteURL(input.URL)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(input.Password) == "" {
		return "", errors.New("访问密码不能为空")
	}
	if m.isSelfAddress(normalized) {
		return "", errors.New("不能添加当前本机 Web 服务的本地访问地址或远程访问地址，请填写其他 OC 的访问地址")
	}
	return normalized, nil
}

// isSelfAddress 判断远端地址是否指向当前本机 OC Manager 自身的 Web 服务（按 host:port 比较）。
func (m *Manager) isSelfAddress(normalizedURL string) bool {
	if m.opts.SelfAddresses == nil {
		return false
	}
	target := canonicalHostPort(normalizedURL)
	if target == "" {
		return false
	}
	targetHost, targetPort, targetErr := net.SplitHostPort(target)
	for _, addr := range m.opts.SelfAddresses() {
		candidate := canonicalHostPort(addr)
		if candidate == target {
			return true
		}
		// 同一端口下的回环/通配地址别名（如 127.0.0.2 访问监听 0.0.0.0 的本机服务）也视为本机
		if targetErr == nil && isLoopbackOrWildcardHost(targetHost) {
			host, port, err := net.SplitHostPort(candidate)
			if err == nil && port == targetPort && isLoopbackOrWildcardHost(host) {
				return true
			}
		}
	}
	return false
}

// isLoopbackOrWildcardHost 判断主机名是否为本地回环或通配地址（忽略 IPv6 方括号）。
func isLoopbackOrWildcardHost(host string) bool {
	host = strings.Trim(host, "[]")
	if host == "localhost" || host == "0.0.0.0" || host == "::" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsUnspecified()
	}
	return false
}

// testLogin 实际登录远端并调用轻量接口 GetCommands 验证 /api/app-call 可用。
func (m *Manager) testLogin(ctx context.Context, baseURL, password string) model.WorkspaceTestResult {
	c, err := newRemoteClient(baseURL, password, m.opts.HTTPClient)
	if err != nil {
		return model.WorkspaceTestResult{OK: false, Message: err.Error(), Status: StatusOffline}
	}
	start := time.Now()
	lctx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	if err := c.login(lctx); err != nil {
		status := StatusOffline
		msg := err.Error()
		if isUnauthorizedError(err) {
			status = StatusUnauthenticated
			msg = "访问密码错误"
		}
		return model.WorkspaceTestResult{OK: false, Message: msg, Status: status}
	}
	tctx, tcancel := context.WithTimeout(ctx, testCallTimeout)
	defer tcancel()
	if _, err := c.call(tctx, "GetCommands", nil); err != nil {
		status := StatusOffline
		msg := "远端接口不可用: " + err.Error()
		if isUnauthorizedError(err) {
			status = StatusUnauthenticated
			msg = "登录会话无效"
		}
		return model.WorkspaceTestResult{OK: false, Message: msg, Status: status}
	}
	return model.WorkspaceTestResult{
		OK:        true,
		Message:   "连接成功",
		Status:    StatusOnline,
		LatencyMs: time.Since(start).Milliseconds(),
	}
}

// dialAndLogin 创建远端客户端并登录；密码为空返回 ErrUnauthorized。
func (m *Manager) dialAndLogin(ctx context.Context, baseURL, password string, base *http.Client) (*remoteClient, error) {
	if strings.TrimSpace(password) == "" {
		return nil, ErrUnauthorized
	}
	c, err := newRemoteClient(baseURL, password, base)
	if err != nil {
		return nil, err
	}
	lctx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	if err := c.login(lctx); err != nil {
		return nil, err
	}
	return c, nil
}

// callErrorText 把未认证错误转成面向调用方的提示。
func callErrorText(err error) error {
	if isUnauthorizedError(err) {
		return errors.New("远端工作区需要重新登录")
	}
	return err
}

// recordCallError 根据调用错误更新节点状态：401 标记需登录，网络错误标记离线，业务错误（远端正常响应）不改状态。
func (m *Manager) recordCallError(n *node, err error) {
	if isUnauthorizedError(err) {
		n.setStatus(StatusUnauthenticated, "远端工作区需要重新登录", 0)
		return
	}
	var he *httpStatusError
	if !errors.As(err, &he) {
		n.setStatus(StatusOffline, err.Error(), 0)
	}
}

// getNode 按 ID 读取远端节点。
func (m *Manager) getNode(id string) *node {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nodes[id]
}

// snapshotRemotesLocked 返回当前所有远端节点配置（调用方需持有 m.mu）。
func (m *Manager) snapshotRemotesLocked() []nodeConfig {
	out := make([]nodeConfig, 0, len(m.order))
	for _, id := range m.order {
		if n := m.nodes[id]; n != nil {
			n.mu.Lock()
			out = append(out, n.cfg)
			n.mu.Unlock()
		}
	}
	return out
}

// snapshotRemotesReplacingLocked 返回把指定节点替换为新配置后的远端节点列表（不修改内存）。
func (m *Manager) snapshotRemotesReplacingLocked(id string, replacement nodeConfig) []nodeConfig {
	out := make([]nodeConfig, 0, len(m.order))
	for _, v := range m.order {
		if v == id {
			out = append(out, replacement)
			continue
		}
		if n := m.nodes[v]; n != nil {
			n.mu.Lock()
			out = append(out, n.cfg)
			n.mu.Unlock()
		}
	}
	return out
}

// snapshotRemotesExcludingLocked 返回排除指定节点后的远端节点列表（不修改内存）。
func (m *Manager) snapshotRemotesExcludingLocked(excludeID string) []nodeConfig {
	out := make([]nodeConfig, 0, len(m.order))
	for _, v := range m.order {
		if v == excludeID {
			continue
		}
		if n := m.nodes[v]; n != nil {
			n.mu.Lock()
			out = append(out, n.cfg)
			n.mu.Unlock()
		}
	}
	return out
}

// snapshotRemotesAppendingLocked 返回追加一个新节点配置后的远端节点列表（不修改内存）。
func (m *Manager) snapshotRemotesAppendingLocked(cfg nodeConfig) []nodeConfig {
	out := m.snapshotRemotesLocked()
	out = append(out, cfg)
	return out
}

// removeOrderLocked 从顺序列表中移除指定 ID（调用方需持有 m.mu）。
func (m *Manager) removeOrderLocked(id string) {
	for i, v := range m.order {
		if v == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			return
		}
	}
}

// stopNodeLoop 取消节点的事件循环并等待退出。
func (m *Manager) stopNodeLoop(n *node) {
	n.mu.Lock()
	cancel := n.cancel
	done := n.done
	n.cancel = nil
	n.done = nil
	n.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
}

// startNodeLoop 启动节点的事件循环（登录 + 订阅 SSE + 断线重连）。
func (m *Manager) startNodeLoop(n *node) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	if !m.started {
		m.started = true
		m.ctx, m.cancel = context.WithCancel(context.Background())
	}
	parent := m.ctx
	// 在 m.mu 临界区内注册 WaitGroup，避免与 Close() 的 Wait 并发导致丢失计数
	m.wg.Add(1)
	m.mu.Unlock()
	ctx, cancel := context.WithCancel(parent)
	n.mu.Lock()
	nodeID := n.cfg.ID
	n.cancel = cancel
	done := make(chan struct{})
	n.done = done
	n.mu.Unlock()
	go func() {
		defer m.wg.Done()
		defer close(done)
		m.runNode(ctx, n, nodeID)
	}()
}

// runNode 是单个远端节点的事件循环：
// 登录 → 在线 → 订阅 /events → 断开后按退避重连；401 时停在该状态等待用户重新登录。
func (m *Manager) runNode(ctx context.Context, n *node, nodeID string) {
	backoff := reconnectMinBackoff
	for {
		if ctx.Err() != nil {
			return
		}
		n.mu.Lock()
		urlStr := n.cfg.URL
		password := n.cfg.Password
		base := n.base
		n.mu.Unlock()
		if strings.TrimSpace(password) == "" {
			n.setStatus(StatusUnauthenticated, "缺少访问密码，请重新登录", 0)
			return
		}
		n.setStatus(StatusConnecting, "", 0)
		client, err := newRemoteClient(urlStr, password, base)
		if err != nil {
			n.setStatus(StatusOffline, err.Error(), 0)
			return
		}
		start := time.Now()
		lctx, cancel := context.WithTimeout(ctx, loginTimeout)
		err = client.login(lctx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if isUnauthorizedError(err) {
				n.mu.Lock()
				n.client = nil
				n.mu.Unlock()
				n.setStatus(StatusUnauthenticated, "访问密码错误，请重新登录", 0)
				return
			}
			n.setStatus(StatusOffline, err.Error(), 0)
			if !sleepWithContext(ctx, backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}
		latency := time.Since(start).Milliseconds()
		n.mu.Lock()
		n.client = client
		n.mu.Unlock()
		n.setStatus(StatusOnline, "", latency)
		backoff = reconnectMinBackoff

		err = client.streamEvents(ctx, func(name, data string) {
			if m.opts.OnEvent != nil {
				m.opts.OnEvent(nodeID, name, data)
			}
		})
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, ErrUnauthorized) {
			n.mu.Lock()
			n.client = nil
			n.mu.Unlock()
			n.setStatus(StatusUnauthenticated, "登录会话已失效，请重新登录", 0)
			return
		}
		n.setStatus(StatusOffline, "连接已断开，正在重连", 0)
		if !sleepWithContext(ctx, backoff) {
			return
		}
		backoff = nextBackoff(backoff)
	}
}

// sleepWithContext 等待 d 或 ctx 取消；返回 false 表示 ctx 已取消。
func sleepWithContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// nextBackoff 将退避时间翻倍，最多到 reconnectMaxBackoff。
func nextBackoff(cur time.Duration) time.Duration {
	next := cur * 2
	if next > reconnectMaxBackoff {
		return reconnectMaxBackoff
	}
	return next
}
