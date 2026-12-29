package tunnel

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"oc-manager/model"
)

// 远程访问（OpenTunnel 隧道）管理器。
//
// 状态机：stopped → provisioning（申请证书）→ connecting → online
//
//	online 断线后进入 reconnecting（指数退避重连）
//	致命错误（证书失败/bad_token 等）进入 error 并停止；用户可重新开启或重置隧道
const (
	StateStopped      = "stopped"
	StateProvisioning = "provisioning"
	StateConnecting   = "connecting"
	StateOnline       = "online"
	StateReconnecting = "reconnecting"
	StateError        = "error"

	certRenewCheckFresh = 12 * time.Hour
	certRenewCheckDue   = time.Minute
	certRenewWindow     = 30 * 24 * time.Hour
	certPollInterval    = 2 * time.Second
	resetTimeout        = 20 * time.Second
)

// Options 是创建 Manager 的参数。
type Options struct {
	// DataDir 隧道身份存储目录；为空时使用 DefaultDataDir()
	DataDir string
	// APIBase 中继 API 地址；为空时读取 OPENTUNNEL_API，否则 https://opentunnel.xyz
	APIBase string
	// Version 上报给中继的客户端版本号
	Version string
	// HTTPClient 可选：测试时注入；默认使用带环境变量代理的客户端
	HTTPClient *http.Client
}

// Manager 管理一条远程访问隧道（启动/停止/状态/重置）。
type Manager struct {
	mu         sync.Mutex
	storage    *identityStorage
	api        *apiClient
	version    string
	httpClient *http.Client
	status     model.RemoteAccessStatus
	running    bool
	cancel     context.CancelFunc
	done       chan struct{}
	target     Target
	cert       atomic.Pointer[certBundle]
}

// NewManager 创建远程访问管理器。
func NewManager(opts Options) *Manager {
	dir := opts.DataDir
	if dir == "" {
		dir = DefaultDataDir()
	}
	version := opts.Version
	if version == "" {
		version = "0.1.0"
	}
	hc := opts.HTTPClient
	if hc == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		// 遵循 HTTPS_PROXY / HTTP_PROXY / ALL_PROXY / NO_PROXY 环境变量
		transport.Proxy = http.ProxyFromEnvironment
		hc = &http.Client{Timeout: apiRequestTimeout, Transport: transport}
	}
	api := newAPIClient(opts.APIBase, version, hc)
	return &Manager{
		storage:    newIdentityStorage(dir),
		api:        api,
		version:    version,
		httpClient: hc,
		status:     model.RemoteAccessStatus{State: StateStopped},
	}
}

// Start 启动远程访问：target 是本机页面 Web 服务地址（host:port）。
// 异步执行，立即返回当前状态；进度与结果通过 Status() 查询。
func (m *Manager) Start(target string) model.RemoteAccessStatus {
	parsed, err := ParseTarget(target)
	if err != nil {
		m.mu.Lock()
		if !m.running {
			m.status = model.RemoteAccessStatus{State: StateError, Error: err.Error()}
		}
		st := m.status
		m.mu.Unlock()
		return st
	}

	m.mu.Lock()
	if m.running {
		st := m.status
		m.mu.Unlock()
		return st
	}
	m.running = true
	m.target = parsed
	m.status = model.RemoteAccessStatus{
		Running:  true,
		State:    StateProvisioning,
		Progress: "正在准备隧道…",
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	done := make(chan struct{})
	m.done = done
	st := m.status
	m.mu.Unlock()

	go func() {
		defer close(done)
		m.run(ctx)
	}()
	return st
}

// Status 返回当前状态快照。
func (m *Manager) Status() model.RemoteAccessStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

// Stop 停止远程访问（等待后台协程退出）。
func (m *Manager) Stop() model.RemoteAccessStatus {
	m.mu.Lock()
	if !m.running {
		st := m.status
		st.Running = false
		m.mu.Unlock()
		return st
	}
	cancel := m.cancel
	done := m.done
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	return m.Status()
}

// Reset 停止并删除当前隧道：调用中继 DELETE 接口并删除本地身份文件。
// 删除中继接口失败时仍会清理本地文件，并在返回状态的 Error 中报告原因。
func (m *Manager) Reset(ctx context.Context) model.RemoteAccessStatus {
	m.Stop()

	id, _ := m.storage.loadIdentity()
	pending, _ := m.storage.loadPending()
	idStr, token := "", ""
	if id != nil {
		idStr, token = id.ID, id.Token
	} else if pending != nil {
		idStr, token = pending.ID, pending.Token
	}

	var errMsg string
	if idStr != "" && token != "" {
		if ctx == nil {
			ctx = context.Background()
		}
		delCtx, cancel := context.WithTimeout(ctx, resetTimeout)
		if err := m.api.deleteTunnel(delCtx, idStr, token); err != nil && !errors.Is(err, context.Canceled) {
			errMsg = "删除远程隧道失败: " + err.Error()
		}
		cancel()
	}
	if err := m.storage.removeAll(); err != nil && errMsg == "" {
		errMsg = err.Error()
	}
	m.cert.Store(nil)
	m.mu.Lock()
	m.status = model.RemoteAccessStatus{State: StateStopped, Error: errMsg}
	st := m.status
	m.mu.Unlock()
	return st
}

// run 是远程访问的主流程：确保身份/证书 → 建立并维持桥接会话。
func (m *Manager) run(ctx context.Context) {
	var fatalErr string
	defer func() {
		m.mu.Lock()
		m.running = false
		m.cancel = nil
		m.done = nil
		if ctx.Err() != nil {
			m.status = model.RemoteAccessStatus{State: StateStopped}
		} else {
			m.status = model.RemoteAccessStatus{State: StateError, Error: fatalErr}
		}
		m.mu.Unlock()
		m.cert.Store(nil)
	}()

	identity, err := m.ensureIdentity(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		fatalErr = err.Error()
		return
	}
	bundle, err := m.loadCertBundle(identity)
	if err != nil {
		fatalErr = err.Error()
		return
	}
	m.cert.Store(bundle)

	m.updateStatus(func(st *model.RemoteAccessStatus) {
		st.State = StateConnecting
		st.URL = PublicURL(identity.Route, identity.Hostname)
		st.Hostname = identity.Hostname
		st.Route = identity.Route
		st.Progress = ""
		st.Error = ""
		if !identity.CertificateExpiry.IsZero() {
			st.CertificateExpiry = identity.CertificateExpiry.UTC().Format(time.RFC3339)
		}
	})

	renewCtx, cancelRenew := context.WithCancel(ctx)
	defer cancelRenew()
	go m.renewLoop(renewCtx, identity, bundle)

	attempt := 0
	for {
		if ctx.Err() != nil {
			return
		}
		res := m.runSession(ctx, identity)
		switch res.kind {
		case sessionEndShutdown:
			return
		case sessionEndFatal:
			fatalErr = res.err
			return
		case sessionEndRetry:
			if res.attached {
				attempt = 0
			}
			delay := bridgeBackoff(attempt)
			attempt++
			m.updateStatus(func(st *model.RemoteAccessStatus) {
				st.State = StateReconnecting
				st.Error = res.err
				st.Progress = ""
				st.Connections = 0
			})
			if !sleepCtx(ctx, delay) {
				return
			}
		}
	}
}

func (m *Manager) runSession(ctx context.Context, identity *Identity) sessionResult {
	cfg := sessionConfig{
		ctx:        ctx,
		identity:   identity,
		route:      identity.Route,
		target:     m.target,
		apiBase:    m.api.base,
		version:    m.version,
		httpClient: m.httpClient,
		certProvider: func() *certBundle {
			return m.cert.Load()
		},
		hooks: sessionHooks{
			onAttached: func(_ string) {
				m.updateStatus(func(st *model.RemoteAccessStatus) {
					st.State = StateOnline
					st.Error = ""
					st.Progress = ""
				})
			},
			onConnCount: func(n int) {
				m.updateStatus(func(st *model.RemoteAccessStatus) {
					st.Connections = n
				})
			},
		},
	}
	sess, err := newSession(cfg)
	if err != nil {
		return sessionResult{kind: sessionEndRetry, err: err.Error()}
	}
	return sess.run()
}

// updateStatus 仅在运行中更新状态字段。
func (m *Manager) updateStatus(fn func(*model.RemoteAccessStatus)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.running {
		return
	}
	fn(&m.status)
}

func (m *Manager) setProgress(text string) {
	m.updateStatus(func(st *model.RemoteAccessStatus) {
		if st.State == StateProvisioning {
			st.Progress = text
		}
	})
}

// ---- 身份与证书 ----

// ensureIdentity 确保本地有可用的隧道身份与证书：
//   - 已有完整身份：向服务端确认证书是否被续期/失败，必要时按原隧道重新申请
//   - 有待签发身份：断点续配（继续轮询证书）
//   - 都没有：新建隧道 + 生成密钥/CSR + 申请并等待证书
func (m *Manager) ensureIdentity(ctx context.Context) (*Identity, error) {
	id, err := m.storage.loadIdentity()
	if err != nil {
		return nil, err
	}
	if id != nil {
		if id.Route == "" {
			route, routeErr := RandomRoute()
			if routeErr != nil {
				return nil, routeErr
			}
			id.Route = route
			if saveErr := m.storage.saveIdentity(id); saveErr != nil {
				return nil, saveErr
			}
		}
		info, apiErr := m.api.getCertificate(ctx, id.ID, id.Token)
		if apiErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// 中继暂时不可用：已有证书未过期时继续使用（协议允许）
			if time.Now().Before(id.CertificateExpiry) {
				return id, nil
			}
			return nil, fmt.Errorf("读取隧道证书失败: %w", apiErr)
		}
		if info != nil {
			switch info.State.Type {
			case "ready":
				if info.State.Certificate != "" && info.State.Certificate != string(id.CertificatePEM) {
					updated, applyErr := applyCertificate(id, info.State)
					if applyErr != nil {
						return nil, applyErr
					}
					if saveErr := m.storage.saveIdentity(updated); saveErr != nil {
						return nil, saveErr
					}
					return updated, nil
				}
				return id, nil
			case "failed":
				return m.provisionExisting(ctx, id.ID, id.Hostname, id.Token, id.Route)
			default:
				// challenge/issuing：已有可用证书就继续使用
				if len(id.CertificatePEM) > 0 && time.Now().Before(id.CertificateExpiry) {
					return id, nil
				}
				return m.provisionExisting(ctx, id.ID, id.Hostname, id.Token, id.Route)
			}
		}
		// 404：服务端没有证书记录，用同一隧道重新申请
		return m.provisionExisting(ctx, id.ID, id.Hostname, id.Token, id.Route)
	}

	pending, err := m.storage.loadPending()
	if err != nil {
		return nil, err
	}
	if pending != nil {
		if pending.Route == "" {
			route, routeErr := RandomRoute()
			if routeErr != nil {
				return nil, routeErr
			}
			pending.Route = route
			if saveErr := m.storage.savePending(pending); saveErr != nil {
				return nil, saveErr
			}
		}
		m.setProgress("继续申请隧道证书…")
		return m.completePending(ctx, pending)
	}

	m.setProgress("正在创建隧道…")
	info, token, err := m.api.createTunnel(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("创建远程隧道失败: %w", err)
	}
	route, err := RandomRoute()
	if err != nil {
		return nil, err
	}
	m.setProgress("正在生成密钥与证书请求…")
	keyPEM, csrPEM, err := generateKeyAndCSR(info.Hostname)
	if err != nil {
		return nil, err
	}
	pending = &PendingIdentity{
		ID:            info.ID,
		Hostname:      info.Hostname,
		Route:         route,
		Token:         token,
		CSR:           csrPEM,
		PrivateKeyPEM: keyPEM,
	}
	if err := m.storage.savePending(pending); err != nil {
		return nil, err
	}
	return m.completePending(ctx, pending)
}

// provisionExisting 用已有隧道（同 id/hostname/token）重新生成密钥与 CSR 并申请证书。
func (m *Manager) provisionExisting(ctx context.Context, id, hostname, token, route string) (*Identity, error) {
	if route == "" {
		r, err := RandomRoute()
		if err != nil {
			return nil, err
		}
		route = r
	}
	m.setProgress("正在生成密钥与证书请求…")
	keyPEM, csrPEM, err := generateKeyAndCSR(hostname)
	if err != nil {
		return nil, err
	}
	pending := &PendingIdentity{
		ID:            id,
		Hostname:      hostname,
		Route:         route,
		Token:         token,
		CSR:           csrPEM,
		PrivateKeyPEM: keyPEM,
	}
	// 清掉旧身份（证书已失效/不存在），只保留 pending，保证断点续配时文件一致
	if err := m.storage.removeAll(); err != nil {
		return nil, err
	}
	if err := m.storage.savePending(pending); err != nil {
		return nil, err
	}
	return m.completePending(ctx, pending)
}

// completePending 提交 CSR 并轮询证书直到签发完成（ready/failed）。
func (m *Manager) completePending(ctx context.Context, pending *PendingIdentity) (*Identity, error) {
	m.setProgress("正在申请证书…")
	if err := m.api.bindCertificate(ctx, pending.ID, pending.Token, pending.CSR); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("提交证书请求失败: %w", err)
	}
	m.setProgress("等待证书签发…")
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		info, err := m.api.getCertificate(ctx, pending.ID, pending.Token)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("查询证书状态失败: %w", err)
		}
		if info != nil {
			switch info.State.Type {
			case "ready":
				identity := &Identity{
					ID:                pending.ID,
					Hostname:          pending.Hostname,
					Route:             pending.Route,
					Token:             pending.Token,
					PrivateKeyPEM:     pending.PrivateKeyPEM,
					CertificatePEM:    []byte(info.State.Certificate),
					ChainPEM:          []byte(info.State.Chain),
					CertificateExpiry: parseExpiry(info.State.Expiry, []byte(info.State.Certificate)),
				}
				if identity.CertificateExpiry.IsZero() {
					return nil, fmt.Errorf("证书缺少到期时间")
				}
				if _, err := buildTLSCertificate(identity.CertificatePEM, identity.ChainPEM, identity.PrivateKeyPEM); err != nil {
					return nil, err
				}
				m.setProgress("保存隧道证书…")
				if err := m.storage.saveIdentity(identity); err != nil {
					return nil, err
				}
				return identity, nil
			case "failed":
				return nil, fmt.Errorf("证书签发失败: %s", info.State.Reason)
			}
		}
		if !sleepCtx(ctx, certPollInterval) {
			return nil, ctx.Err()
		}
	}
}

func parseExpiry(expiry string, certificatePEM []byte) time.Time {
	if expiry != "" {
		if t, err := time.Parse(time.RFC3339, expiry); err == nil {
			return t
		}
	}
	return parseCertificateExpiry(certificatePEM)
}

func applyCertificate(id *Identity, state certState) (*Identity, error) {
	updated := *id
	updated.CertificatePEM = []byte(state.Certificate)
	updated.ChainPEM = []byte(state.Chain)
	updated.CertificateExpiry = parseExpiry(state.Expiry, updated.CertificatePEM)
	if updated.CertificateExpiry.IsZero() {
		return nil, fmt.Errorf("证书缺少到期时间")
	}
	if _, err := buildTLSCertificate(updated.CertificatePEM, updated.ChainPEM, updated.PrivateKeyPEM); err != nil {
		return nil, err
	}
	return &updated, nil
}

func (m *Manager) loadCertBundle(id *Identity) (*certBundle, error) {
	return newCertBundle(id.CertificatePEM, id.ChainPEM, id.PrivateKeyPEM, id.CertificateExpiry)
}

// renewLoop 定期检查服务端续期后的证书；续期后新连接使用新证书，不中断已有连接。
func (m *Manager) renewLoop(ctx context.Context, id *Identity, initial *certBundle) {
	// 拷贝一份身份用于续期读写：id 同时被会话读取（Token/Hostname 等），
	// 不在共享指针上原地修改证书字段，避免并发读写与脆弱约定
	currentID := *id
	current := initial
	for {
		if ctx.Err() != nil {
			return
		}
		due := !current.expiry.IsZero() && time.Until(current.expiry) < certRenewWindow
		interval := certRenewCheckFresh
		if due {
			interval = certRenewCheckDue
		}
		if !sleepCtx(ctx, interval) {
			return
		}
		info, err := m.api.getCertificate(ctx, currentID.ID, currentID.Token)
		if err != nil || info == nil || info.State.Type != "ready" {
			continue
		}
		if info.State.Certificate == "" || info.State.Certificate == string(currentID.CertificatePEM) {
			continue
		}
		updated, err := applyCertificate(&currentID, info.State)
		if err != nil {
			continue
		}
		currentID = *updated
		if err := m.storage.saveIdentity(updated); err != nil {
			// 保存失败不影响当前进程使用新证书，下次再试
		}
		bundle, err := m.loadCertBundle(updated)
		if err != nil {
			continue
		}
		current = bundle
		m.cert.Store(bundle)
		m.updateStatus(func(st *model.RemoteAccessStatus) {
			st.CertificateExpiry = updated.CertificateExpiry.UTC().Format(time.RFC3339)
		})
	}
}

// bridgeBackoff 计算桥接重连退避（250ms → 30s，在 [base/2, base] 间随机）。
func bridgeBackoff(attempt int) time.Duration {
	base := bridgeBackoffMin
	for i := 0; i < attempt && base < bridgeBackoffMax; i++ {
		base *= 2
	}
	if base > bridgeBackoffMax {
		base = bridgeBackoffMax
	}
	half := base / 2
	if half <= 0 {
		return base
	}
	return half + time.Duration(rand.Int63n(int64(half)+1))
}
