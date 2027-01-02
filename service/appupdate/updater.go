// Package appupdate 实现 OC Manager 客户端自身更新：
// 版本检查（GitHub 公开仓库 Releases）→ 后台下载 → 校验就绪 → 生成替换脚本并退出重启。
//
// 设计要点（对齐 service/opencode/updater.go 的成熟模式）：
//   - 更新源为 GitHub 公开仓库 Mrsandman327/OC-Manager 的最新 Release；
//   - 资产按当前变体/平台/架构命名：
//     - 桌面版 oc-manager-{windows|linux|darwin}-{amd64|arm64}[.exe]
//     - 服务版 oc-manager-server-{windows|linux|darwin}-{amd64|arm64}[.exe]
//     前缀由 build tag 决定（见 variant_desktop.go / variant_server.go）
//   - 检查与下载走同一代理链（应用显式代理 > 环境变量 > 系统代理 > 直连），
//     重定向只允许 GitHub 域名；
//   - 下载到 <exeDir>/.update-oc/，完成后跑 `新文件 --version` 校验版本；
//   - 应用阶段生成外部替换脚本：等待当前 PID 退出 → 备份旧 exe → 替换 → 再校验 →
//     启动新 exe；失败恢复 .bak 并启动旧版；
//   - 只重启 OC Manager 进程：退出时跳过停止 opencode 服务（app.go 的 ServiceShutdown 配合），
//     新实例启动后由现有 GetWebStatus/自动发现逻辑重连仍在运行的 opencode 服务。
package appupdate

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"oc-manager/internal/executil"
	"oc-manager/internal/sysproxy"
	"oc-manager/internal/versionutil"
	"oc-manager/model"
)

const (
	// githubRepo 公开仓库（owner/name）。
	githubRepo = "Mrsandman327/OC-Manager"
	// githubLatestAPI 最新 Release 查询地址。
	githubLatestAPI = "https://api.github.com/repos/" + githubRepo + "/releases/latest"
	// githubDownloadFmt 资产下载地址模板（tag 约定为 vX.Y.Z）。
	githubDownloadFmt = "https://github.com/" + githubRepo + "/releases/download/v%s/%s"
	// githubLatestPage GitHub Releases 最新版本网页地址：
	// 302 跳到 /releases/tag/<tag>，不占用 GitHub API 配额，用于 API 限流时回退查询。
	githubLatestPage = "https://github.com/" + githubRepo + "/releases/latest"
	// updateDirName 更新缓冲目录名（与 exe 同级：<exeDir>/.update-oc）。
	updateDirName = ".update-oc"
	// updateStateNameSuffix 状态持久化文件名后缀（实际文件名为 <appAssetPrefix>.state.json）。
	updateStateNameSuffix = ".state.json"
	// updateProgressTick 下载进度落内存的节流间隔。
	updateProgressTick = 300 * time.Millisecond
	// versionCheckTimeout 检查最新版本 / 查询资产摘要的总超时（下载大文件不设总超时）。
	versionCheckTimeout = 20 * time.Second
)

// versionRe 版本号字符集白名单（版本直接拼进下载 URL，必须防路径注入）。
var versionRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.\-+]*$`)

// errUpdateCancelled 用户主动取消下载（不进入失败状态）。
var errUpdateCancelled = errors.New("更新已取消")

// platformAssetName 返回当前平台、当前变体（桌面版 / 服务版）对应的更新资产文件名。
// 命名约定：<appAssetPrefix>-<goos>-<goarch>[.exe]，前缀由 build tag 决定：
// 桌面版 oc-manager-*，服务版 oc-manager-server-*（见 variant_desktop.go / variant_server.go）。
func platformAssetName() (string, error) {
	switch runtime.GOARCH {
	case "amd64", "arm64":
	default:
		return "", fmt.Errorf("当前平台暂不支持客户端自动更新（%s/%s）", runtime.GOOS, runtime.GOARCH)
	}
	var ext string
	switch runtime.GOOS {
	case "windows":
		ext = ".exe"
	case "linux", "darwin":
		ext = ""
	default:
		return "", fmt.Errorf("当前平台暂不支持客户端自动更新（%s/%s）", runtime.GOOS, runtime.GOARCH)
	}
	return fmt.Sprintf("%s-%s-%s%s", appAssetPrefix, runtime.GOOS, runtime.GOARCH, ext), nil
}

// newBinaryName 下载/就绪文件名；Windows 需要 .exe 后缀才能执行 --version 校验。
// 文件名带变体前缀（appAssetPrefix）：桌面版 oc-manager.new(.exe)、
// 服务版 oc-manager-server.new(.exe) —— 两版同目录时共用 <exeDir>/.update-oc，
// 不区分就会把对方的二进制当成自己的更新包。
func newBinaryName() string {
	if runtime.GOOS == "windows" {
		return appAssetPrefix + ".new.exe"
	}
	return appAssetPrefix + ".new"
}

// taskTempName 返回某次下载任务专属的临时文件名（带任务代号 gen）。
// 取消后立刻重下同一版本时，旧任务与新任务各写各的文件，互不删除/改名覆盖；
// 任务完成后在锁内确认仍是当前任务，才改名为固定的 newBinaryName()。
func taskTempName(gen uint64) string {
	if runtime.GOOS == "windows" {
		return fmt.Sprintf("%s.new.%d.exe", appAssetPrefix, gen)
	}
	return fmt.Sprintf("%s.new.%d", appAssetPrefix, gen)
}

// exePath 返回当前运行中的 OC Manager 可执行文件绝对路径。
func exePath() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(p) {
		if abs, aerr := filepath.Abs(p); aerr == nil {
			p = abs
		}
	}
	return p, nil
}

// updateDir 返回更新缓冲目录（与 exe 同级：<exeDir>/.update-oc）。
func updateDir() (string, error) {
	exe, err := exePath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(exe), updateDirName), nil
}

// ============================
// 任务状态（内存 + 持久化）
// ============================

var updateManager = struct {
	mu     sync.Mutex
	status model.AppUpdateStatus
	cancel chan struct{} // 非 nil 表示下载在途
	gen    uint64        // 下载任务代号：取消后重下同版本时，旧任务收尾不得覆盖新任务状态
	loaded bool
}{}

func stateFilePath() string {
	dir, err := updateDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, appAssetPrefix+updateStateNameSuffix)
}

// ensureLoaded 首次调用时从磁盘恢复状态（幂等）。
// 只恢复「已下载就绪」状态；下载中/应用中/重启中说明上次进程已退出，相关流程已不在本进程，
// 归一到 idle 并清理旧状态文件。
func ensureLoaded() {
	updateManager.mu.Lock()
	defer updateManager.mu.Unlock()
	if updateManager.loaded {
		return
	}
	updateManager.loaded = true
	updateManager.status = model.AppUpdateStatus{Phase: model.AppUpdatePhaseIdle}
	path := stateFilePath()
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var st model.AppUpdateStatus
	if json.Unmarshal(data, &st) != nil {
		return
	}
	if st.Phase == model.AppUpdatePhaseReady && st.Version != "" {
		updateManager.status = st
		return
	}
	_ = os.Remove(path)
}

// persistLocked 持久化状态（调用方需持锁）：ready / restarting 写盘，其余状态删掉状态文件。
func persistLocked() {
	path := stateFilePath()
	if path == "" {
		return
	}
	switch updateManager.status.Phase {
	case model.AppUpdatePhaseReady, model.AppUpdatePhaseRestarting:
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		if data, err := json.MarshalIndent(updateManager.status, "", "  "); err == nil {
			_ = os.WriteFile(path, data, 0o644)
		}
	default:
		_ = os.Remove(path)
	}
}

// GetStatus 返回当前更新状态。
// 若 ready 记录的版本已等于当前运行版本（例如用户手动替换了 exe），清理旧状态与更新文件。
func GetStatus(currentVersion string) model.AppUpdateStatus {
	ensureLoaded()
	updateManager.mu.Lock()
	defer updateManager.mu.Unlock()
	st := updateManager.status
	if st.Phase == model.AppUpdatePhaseReady && st.Version != "" &&
		versionutil.Normalize(st.Version) == versionutil.Normalize(currentVersion) {
		updateManager.status = model.AppUpdateStatus{Phase: model.AppUpdatePhaseIdle}
		persistLocked()
		if dir, err := updateDir(); err == nil {
			_ = os.Remove(filepath.Join(dir, newBinaryName()))
		}
		return updateManager.status
	}
	return st
}

// Cancel 取消正在进行的客户端更新下载（保留状态/文件，重新下载会覆盖）。
func Cancel() model.AppUpdateStatus {
	ensureLoaded()
	updateManager.mu.Lock()
	if updateManager.cancel != nil {
		close(updateManager.cancel)
		updateManager.cancel = nil
	}
	if updateManager.status.Phase == model.AppUpdatePhaseDownloading {
		updateManager.status = model.AppUpdateStatus{Phase: model.AppUpdatePhaseIdle}
		persistLocked()
	}
	st := updateManager.status
	updateManager.mu.Unlock()
	return st
}

// failStatus 记录失败状态；下载/应用/重启进行中时不覆盖当前状态。
func failStatus(msg string) model.AppUpdateStatus {
	updateManager.mu.Lock()
	defer updateManager.mu.Unlock()
	switch updateManager.status.Phase {
	case model.AppUpdatePhaseDownloading, model.AppUpdatePhaseApplying, model.AppUpdatePhaseRestarting:
		return updateManager.status
	}
	updateManager.status = model.AppUpdateStatus{Phase: model.AppUpdatePhaseFailed, Error: msg}
	return updateManager.status
}

// ============================
// 版本检查
// ============================

// CheckLatest 查询 OC Manager 公开仓库最新 Release 并比较版本。
// 请求走与下载相同的代理链（GitHub 在国内可能需要代理）。
// 先走 GitHub API（可拿到更新备注）；遇到限流（403/429）或请求失败时，
// 回退到 releases/latest 网页重定向查询版本（不占 API 配额，见 checkLatestViaRedirect）。
func CheckLatest(currentVersion string, proxy model.ProxyConfig) model.AppVersionCheckResult {
	res := model.AppVersionCheckResult{CurrentVersion: currentVersion, IsLatest: false}
	current := versionutil.Normalize(currentVersion)
	if current == "" || !versionRe.MatchString(current) {
		res.Error = "无法识别的当前版本号: " + currentVersion
		return res
	}
	asset, err := platformAssetName()
	if err != nil {
		res.Error = err.Error()
		return res
	}
	client := newHTTPClient(proxy)
	ctx, cancel := context.WithTimeout(context.Background(), versionCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubLatestAPI, nil)
	if err != nil {
		res.Error = "构造版本检查请求失败"
		return res
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "oc-manager-self-update")
	resp, err := client.Do(req)
	if err != nil {
		// API 请求失败（网络/超时）：先尝试网页重定向查询（共享同一超时预算），再返回原错误
		if rr := checkLatestViaRedirect(ctx, current, asset, proxy); rr.Error == "" {
			return rr
		}
		res.Error = friendlyNetErr(err, "获取最新版本信息")
		return res
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// 403/429：未登录 API 配额耗尽（常见于代理共享出口 IP）；404：暂无 Release。
		// 都尝试回退到 releases/latest 网页重定向（不占 API 配额）。
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusNotFound {
			if rr := checkLatestViaRedirect(ctx, current, asset, proxy); rr.Error == "" {
				return rr
			}
		}
		switch resp.StatusCode {
		case http.StatusNotFound:
			res.Error = "发布页暂无可用版本（GitHub Releases 为空）"
		case http.StatusForbidden, http.StatusTooManyRequests:
			res.Error = "获取最新版本信息失败：GitHub 接口访问受限，请稍后重试"
		default:
			res.Error = fmt.Sprintf("获取最新版本信息失败（HTTP %d）", resp.StatusCode)
		}
		return res
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		res.Error = "读取版本信息失败"
		return res
	}
	var payload struct {
		TagName string `json:"tag_name"`
		Body    string `json:"body"`
		Assets  []struct {
			Name string `json:"name"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || strings.TrimSpace(payload.TagName) == "" {
		res.Error = "解析版本信息失败"
		return res
	}
	latest := versionutil.Normalize(payload.TagName)
	if !versionRe.MatchString(latest) {
		res.Error = "最新版本号格式异常"
		return res
	}
	res.LatestVersion = latest
	found := false
	for _, a := range payload.Assets {
		if a.Name == asset {
			found = true
			break
		}
	}
	if !found {
		res.Error = fmt.Sprintf("最新版本 %s 未提供当前平台资产（%s）", latest, asset)
		return res
	}
	res.AssetName = asset
	notes := strings.TrimSpace(payload.Body)
	if r := []rune(notes); len(r) > 300 {
		notes = string(r[:300]) + "…"
	}
	res.Notes = notes
	res.IsLatest = versionutil.Compare(current, latest) >= 0
	return res
}

// checkLatestViaRedirect 不调用 GitHub API 查询最新版本：
// GET /releases/latest 并禁止自动跟随重定向，从 Location 的 /releases/tag/<tag> 解析版本号，
// 再用 HEAD 检查当前平台资产是否存在。用于绕开 GitHub API 未登录配额限制。
// ctx 复用 CheckLatest 的总超时预算（API 已耗时不会额外再叠加一轮超时）。
// 该路径拿不到 Release 备注（Notes 为空），前端会使用默认文案。
func checkLatestViaRedirect(ctx context.Context, current, asset string, proxy model.ProxyConfig) model.AppVersionCheckResult {
	res := model.AppVersionCheckResult{CurrentVersion: current, IsLatest: false}
	client := newHTTPClient(proxy)
	// 不自动跟随重定向：只读 Location 头
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubLatestPage, nil)
	if err != nil {
		res.Error = "构造版本检查请求失败"
		return res
	}
	req.Header.Set("User-Agent", "oc-manager-self-update")
	req.Header.Set("Accept", "text/html")
	resp, err := client.Do(req)
	if err != nil {
		res.Error = friendlyNetErr(err, "获取最新版本信息")
		return res
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		res.Error = "发布页暂无可用版本（GitHub Releases 为空）"
		return res
	}
	tag, ok := parseReleaseTagFromLocation(resp.Header.Get("Location"))
	if !ok {
		res.Error = "发布页暂无可用版本（GitHub Releases 为空）"
		return res
	}
	latest := versionutil.Normalize(tag)
	if latest == "" || !versionRe.MatchString(latest) {
		res.Error = "最新版本号格式异常"
		return res
	}
	// 明确 404 才判定当前平台资产缺失；其他网络异常不阻塞检查（下载时会再报错）。
	if missing, checkErr := headAssetMissing(ctx, client, latest, asset); checkErr == nil && missing {
		res.LatestVersion = latest
		res.Error = fmt.Sprintf("最新版本 %s 未提供当前平台资产（%s）", latest, asset)
		return res
	}
	res.LatestVersion = latest
	res.AssetName = asset
	res.IsLatest = versionutil.Compare(current, latest) >= 0
	return res
}

// parseReleaseTagFromLocation 从 releases/latest 的 Location 头解析 tag。
// 只接受 github.com 域名（或相对路径）下的 /releases/tag/<tag>，其余返回 false。
func parseReleaseTagFromLocation(loc string) (string, bool) {
	loc = strings.TrimSpace(loc)
	if loc == "" {
		return "", false
	}
	u, err := url.Parse(loc)
	if err != nil {
		return "", false
	}
	if u.Host != "" {
		host := strings.ToLower(u.Hostname())
		if host != "github.com" && host != "www.github.com" {
			return "", false
		}
	}
	p := u.EscapedPath()
	const marker = "/releases/tag/"
	idx := strings.Index(p, marker)
	if idx < 0 {
		return "", false
	}
	tag, err := url.PathUnescape(p[idx+len(marker):])
	if err != nil {
		return "", false
	}
	tag = strings.TrimSuffix(strings.TrimSpace(tag), "/")
	if tag == "" {
		return "", false
	}
	return tag, true
}

// headAssetMissing 对资产下载地址发 HEAD（不跟随重定向）：明确 404 返回 missing=true。
// 资产存在时 GitHub 返回 302（不跟随即可判定存在），缺失时返回 404。
func headAssetMissing(ctx context.Context, client *http.Client, version, asset string) (missing bool, err error) {
	urlStr := fmt.Sprintf(githubDownloadFmt, version, asset)
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, urlStr, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "oc-manager-self-update")
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusNotFound, nil
}

// friendlyNetErr 把网络错误归类为简短中文提示，避免把完整 URL（含签名参数）暴露到界面。
func friendlyNetErr(err error, prefix string) string {
	if err == nil {
		return prefix + "失败，请检查网络或代理设置"
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		inner := ue.Err.Error()
		// 重定向白名单/次数限制返回的就是简短中文，原样透出
		if strings.HasPrefix(inner, "下载被重定向") || strings.HasPrefix(inner, "下载重定向") {
			return inner
		}
	}
	var ne net.Error
	if (errors.As(err, &ne) && ne.Timeout()) || errors.Is(err, context.DeadlineExceeded) {
		return prefix + "超时，请检查网络或代理设置"
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "no such host"):
		return prefix + "失败：无法解析服务器地址"
	case strings.Contains(msg, "connection refused"), strings.Contains(msg, "connectex"):
		return prefix + "失败：无法连接服务器或代理"
	case strings.Contains(msg, "certificate"), strings.Contains(msg, "tls"):
		return prefix + "失败：安全连接异常"
	default:
		return prefix + "失败，请检查网络或代理设置"
	}
}

// ============================
// HTTP 客户端（代理链 + GitHub 域名白名单）
// ============================

// newHTTPClient 构造更新客户端：按代理配置走代理、无总超时（大文件）、重定向仅允许 GitHub 域。
//
// 代理优先级：应用内显式配置（ProxyEnabled）> 环境变量 > 系统代理（见 internal/sysproxy）> 直连。
func newHTTPClient(proxy model.ProxyConfig) *http.Client {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout: 15 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	if proxy.ProxyEnabled {
		if u, err := url.Parse(proxy.ProxyURL()); err == nil {
			transport.Proxy = http.ProxyURL(u)
		} else {
			// 应用内代理地址格式异常：不要停在 ProxyFromEnvironment 静默直连，
			// 回退到与环境变量/系统代理一致的代理链。
			transport.Proxy = sysproxy.ProxyFunc()
		}
	} else {
		// 未显式启用代理：环境变量优先，其次系统代理，最后直连。
		transport.Proxy = sysproxy.ProxyFunc()
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			h := strings.ToLower(req.URL.Hostname())
			// 允许：github.com / *.github.com（api 与 release 页）、*.githubusercontent.com
			// （GitHub Releases 下载会 302 到 release-assets.githubusercontent.com）。
			allowed := h == "github.com" || strings.HasSuffix(h, ".github.com") ||
				h == "githubusercontent.com" || strings.HasSuffix(h, ".githubusercontent.com")
			if !allowed {
				return fmt.Errorf("下载被重定向到非官方域: %s", req.URL.Host)
			}
			if len(via) >= 5 {
				return errors.New("下载重定向次数过多")
			}
			return nil
		},
	}
}

// ============================
// 下载
// ============================

// StartUpdate 在后台下载指定版本的客户端更新包（已下载就绪 / 下载中则直接返回当前状态）。
func StartUpdate(version string, proxy model.ProxyConfig) model.AppUpdateStatus {
	ensureLoaded()
	v := versionutil.Normalize(version)
	if v == "" || !versionRe.MatchString(v) || strings.ContainsAny(v, "/\\") {
		return failStatus("版本号无效")
	}
	asset, err := platformAssetName()
	if err != nil {
		return failStatus(err.Error())
	}
	dir, err := updateDir()
	if err != nil {
		return failStatus("无法定位更新目录")
	}
	// 预检目录可写：替换需要写 exe 同级目录（便携部署；只读安装目录提示手动更新）
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return failStatus("更新目录不可写，请手动下载替换")
	}
	updateManager.mu.Lock()
	switch updateManager.status.Phase {
	case model.AppUpdatePhaseDownloading, model.AppUpdatePhaseApplying, model.AppUpdatePhaseRestarting:
		st := updateManager.status
		updateManager.mu.Unlock()
		return st
	case model.AppUpdatePhaseReady:
		if versionutil.Normalize(updateManager.status.Version) == v {
			st := updateManager.status
			updateManager.mu.Unlock()
			return st
		}
	}
	// 开新下载任务：旧的就绪文件/半成品都清掉（20MB 体量，不做跨任务断点续传）
	newPath := filepath.Join(dir, newBinaryName())
	_ = os.Remove(newPath)
	_ = os.Remove(newPath + ".part")
	updateManager.gen++
	gen := updateManager.gen
	updateManager.status = model.AppUpdateStatus{Phase: model.AppUpdatePhaseDownloading, Version: v}
	cancel := make(chan struct{})
	updateManager.cancel = cancel
	persistLocked()
	updateManager.mu.Unlock()

	go runDownload(v, asset, dir, proxy, cancel, gen)
	updateManager.mu.Lock()
	st := updateManager.status
	updateManager.mu.Unlock()
	return st
}

// isCurrentTask 判断任务收尾时是否仍是当前活跃的下载任务（调用方需持锁）。
// 取消后立即重下同版本时，旧任务（gen 不同）不得写入 ready/failed。
func isCurrentTask(version string, gen uint64) bool {
	return updateManager.gen == gen &&
		updateManager.status.Phase == model.AppUpdatePhaseDownloading &&
		updateManager.status.Version == version
}

// runDownload 后台下载 + 校验；完成后置 ready，失败置 failed。
// 下载/校验阶段只操作本任务专属的临时文件（见 taskTempName），
// 仅在最后持锁确认仍是当前任务时，才改名为固定就绪文件名并置 ready。
func runDownload(version, asset, dir string, proxy model.ProxyConfig, cancel chan struct{}, gen uint64) {
	newPath := filepath.Join(dir, newBinaryName())
	// 校验用临时文件放在本任务专属子目录：旧版资产执行 --version 会走完整启动流程，
	// 在 exe 同级创建 agentdatas/ 等目录；放子目录里可随任务结束整体 RemoveAll 清理。
	verifyDir := filepath.Join(dir, fmt.Sprintf("verify-%d", gen))
	tempPath := filepath.Join(verifyDir, taskTempName(gen))
	partPath := tempPath + ".part"
	// 无论成功、失败还是取消，退出时清理本任务校验目录（含旧资产启动产生的副产物）；
	// 成功时 tempPath 已改名为固定就绪文件，这里不会误伤。
	defer func() {
		_ = os.RemoveAll(verifyDir)
	}()
	urlStr := fmt.Sprintf(githubDownloadFmt, version, asset)
	if err := downloadFile(urlStr, partPath, proxy, cancel); err != nil {
		if errors.Is(err, errUpdateCancelled) {
			return // 取消：状态已由 Cancel 置 idle
		}
		finishFailed(version, gen, err.Error())
		return
	}
	if isCancelled(cancel) {
		return
	}
	// GitHub Release 资产带 digest（sha256:<hex>）时再做一次完整性校验；
	// 拿不到 digest（旧 Release / API 异常）时跳过，由下面的 --version 预检兜底。
	if digest := fetchAssetDigest(version, asset, proxy); digest != "" {
		sum, herr := fileSHA256(partPath)
		if herr != nil || !strings.EqualFold(sum, digest) {
			finishFailed(version, gen, "更新包校验失败（sha256 不匹配）")
			return
		}
	}
	if isCancelled(cancel) {
		return
	}
	if err := os.Rename(partPath, tempPath); err != nil {
		finishFailed(version, gen, "保存更新文件失败，请检查目录权限")
		return
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(tempPath, 0o755)
	}
	got, err := probeAppVersion(tempPath)
	if err != nil || got != version {
		finishFailed(version, gen, probeFailMessage(version, got, err))
		return
	}
	updateManager.mu.Lock()
	if isCurrentTask(version, gen) {
		_ = os.Remove(newPath)
		if rerr := os.Rename(tempPath, newPath); rerr != nil {
			updateManager.status = model.AppUpdateStatus{Phase: model.AppUpdatePhaseFailed, Version: version, Error: "保存更新文件失败，请检查目录权限"}
		} else {
			updateManager.status = model.AppUpdateStatus{Phase: model.AppUpdatePhaseReady, Version: version}
		}
		updateManager.cancel = nil
		persistLocked()
	}
	updateManager.mu.Unlock()
}

// fetchAssetDigest 查询指定 Release 目标资产的 GitHub digest，返回去掉 "sha256:" 前缀的十六进制串。
// 无法获取、无 digest 字段或格式不符时返回空串（调用方跳过摘要校验，不因此中断更新）。
func fetchAssetDigest(version, asset string, proxy model.ProxyConfig) string {
	urlStr := fmt.Sprintf("https://api.github.com/repos/%s/releases/tags/v%s", githubRepo, version)
	client := newHTTPClient(proxy)
	ctx, cancel := context.WithTimeout(context.Background(), versionCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "oc-manager-self-update")
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return ""
	}
	return parseAssetDigest(body, asset)
}

// parseAssetDigest 从 GitHub Release 详情 JSON 中取出目标资产的 sha256 digest。
// 只接受 "sha256:" + 64 位十六进制；没有匹配资产或格式不符返回空串。
func parseAssetDigest(body []byte, asset string) string {
	var payload struct {
		Assets []struct {
			Name   string `json:"name"`
			Digest string `json:"digest"`
		} `json:"assets"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return ""
	}
	for _, a := range payload.Assets {
		if a.Name != asset {
			continue
		}
		d := strings.TrimSpace(strings.ToLower(a.Digest))
		if strings.HasPrefix(d, "sha256:") && len(d) == len("sha256:")+64 {
			return strings.TrimPrefix(d, "sha256:")
		}
		return ""
	}
	return ""
}

// fileSHA256 计算文件 sha256，返回小写十六进制串。
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// finishFailed 下载流程失败：仅当仍是本次下载任务时写入 failed 状态。
func finishFailed(version string, gen uint64, msg string) {
	updateManager.mu.Lock()
	if isCurrentTask(version, gen) {
		updateManager.status = model.AppUpdateStatus{Phase: model.AppUpdatePhaseFailed, Version: version, Error: msg}
		updateManager.cancel = nil
		persistLocked()
	}
	updateManager.mu.Unlock()
}

func isCancelled(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// downloadFile 下载 urlStr 到 partPath（覆盖写，支持取消）；进度写回状态。
func downloadFile(urlStr, partPath string, proxy model.ProxyConfig, cancel chan struct{}) error {
	ctx, cancelFn := context.WithCancel(context.Background())
	defer cancelFn()
	go func() {
		select {
		case <-cancel:
			cancelFn()
		case <-ctx.Done():
		}
	}()
	client := newHTTPClient(proxy)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return errors.New("构造下载请求失败")
	}
	req.Header.Set("User-Agent", "oc-manager-self-update")
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return errUpdateCancelled
		}
		return errors.New(friendlyNetErr(err, "下载"))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if ctx.Err() != nil {
			return errUpdateCancelled
		}
		if resp.StatusCode == http.StatusNotFound {
			return errors.New("下载失败：该版本未提供当前平台安装包（HTTP 404）")
		}
		return fmt.Errorf("下载失败（HTTP %d）", resp.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(partPath), 0o755); err != nil {
		return errors.New("创建更新目录失败，请检查目录权限")
	}
	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return errors.New("写入更新文件失败，请检查目录权限")
	}
	defer f.Close()

	updateManager.mu.Lock()
	if updateManager.status.Phase == model.AppUpdatePhaseDownloading {
		updateManager.status.Total = resp.ContentLength
		updateManager.status.Downloaded = 0
	}
	updateManager.mu.Unlock()

	buf := make([]byte, 32*1024)
	var downloaded int64
	lastReport := time.Time{}
	for {
		if isCancelled(cancel) {
			return errUpdateCancelled
		}
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				return errors.New("写入更新文件失败，请检查磁盘空间或目录权限")
			}
			downloaded += int64(n)
			if time.Since(lastReport) >= updateProgressTick {
				lastReport = time.Now()
				updateManager.mu.Lock()
				if updateManager.status.Phase == model.AppUpdatePhaseDownloading {
					updateManager.status.Downloaded = downloaded
				}
				updateManager.mu.Unlock()
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				break
			}
			if isCancelled(cancel) || ctx.Err() != nil {
				return errUpdateCancelled
			}
			return errors.New(friendlyNetErr(rerr, "下载"))
		}
	}
	if isCancelled(cancel) {
		return errUpdateCancelled
	}
	updateManager.mu.Lock()
	if updateManager.status.Phase == model.AppUpdatePhaseDownloading {
		updateManager.status.Downloaded = downloaded
		if updateManager.status.Total < downloaded {
			updateManager.status.Total = downloaded
		}
	}
	updateManager.mu.Unlock()
	return nil
}

// errEmptyVersionOutput 表示二进制执行 --version 后没有输出版本号（常见于旧版资产不支持该参数）。
var errEmptyVersionOutput = errors.New("无法解析版本输出")

// errProbeTimeout 表示 --version 校验超时（旧资产会进入完整启动流程，迟迟不退出）。
var errProbeTimeout = errors.New("版本校验超时")

// probeTimeout 执行 --version 的超时：正常新版在 main 开头即返回（毫秒级），
// 超时只会出现在不支持 --version 的旧资产上，故取较短值。
const probeTimeout = 2 * time.Second

// probeAppVersion 执行 `<bin> --version` 并解析版本号（输出为纯版本号，如 "2.1.4"）。
func probeAppVersion(binPath string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath, "--version")
	executil.SetHideWindow(cmd, true)
	out, err := cmd.Output()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", errProbeTimeout
		}
		return "", err
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) == 0 {
		return "", errEmptyVersionOutput
	}
	return versionutil.Normalize(fields[len(fields)-1]), nil
}

// probeFailMessage 生成版本校验失败的简短提示（不暴露内部路径/系统错误细节）。
func probeFailMessage(want, got string, err error) string {
	if err != nil {
		if errors.Is(err, errEmptyVersionOutput) || errors.Is(err, errProbeTimeout) {
			return "更新包校验失败：资产不支持 --version 校验（请确认资产由当前版本构建）"
		}
		return "更新包校验失败：无法执行版本校验"
	}
	return fmt.Sprintf("更新包校验失败（期望 %s，实际 %s）", want, got)
}

// Apply 应用已就绪的客户端更新：预检 → 生成并启动替换脚本 → 状态置 restarting 返回。
// 调用方（app.go）在收到 restarting 后延迟退出当前进程，由脚本完成替换与重启。
// 进入时立即把状态切到 applying 占位，防止并发/连点导致启动多个替换脚本互相回滚。
func Apply(currentVersion string) model.AppUpdateStatus {
	ensureLoaded()
	updateManager.mu.Lock()
	if updateManager.status.Phase != model.AppUpdatePhaseReady {
		st := updateManager.status
		updateManager.mu.Unlock()
		return st
	}
	version := updateManager.status.Version
	updateManager.status = model.AppUpdateStatus{Phase: model.AppUpdatePhaseApplying, Version: version}
	updateManager.mu.Unlock()

	fail := func(msg string) model.AppUpdateStatus {
		updateManager.mu.Lock()
		updateManager.status = model.AppUpdateStatus{Phase: model.AppUpdatePhaseFailed, Version: version, Error: msg}
		updateManager.mu.Unlock()
		return model.AppUpdateStatus{Phase: model.AppUpdatePhaseFailed, Version: version, Error: msg}
	}
	dir, err := updateDir()
	if err != nil {
		return fail("无法定位更新目录")
	}
	want := versionutil.Normalize(version)
	if want == "" {
		return fail("版本号无效")
	}
	if want == versionutil.Normalize(currentVersion) {
		// 与 GetStatus 口径一致：已经升级到该版本（例如用户手动替换了 exe），
		// 清掉就绪状态与更新文件，返回 idle，避免前端误报失败。
		updateManager.mu.Lock()
		updateManager.status = model.AppUpdateStatus{Phase: model.AppUpdatePhaseIdle}
		persistLocked()
		updateManager.mu.Unlock()
		_ = os.Remove(filepath.Join(dir, newBinaryName()))
		return model.AppUpdateStatus{Phase: model.AppUpdatePhaseIdle}
	}
	newPath := filepath.Join(dir, newBinaryName())
	if _, err := os.Stat(newPath); err != nil {
		return fail("就绪的更新文件已丢失，请重新下载")
	}
	oldPath, err := exePath()
	if err != nil {
		return fail("无法定位当前可执行文件")
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(newPath, 0o755)
	}
	got, perr := probeAppVersion(newPath)
	if perr != nil || got != want {
		return fail(probeFailMessage(want, got, perr))
	}
	bakPath := oldPath + ".bak"
	scriptPath, err := writeApplyScript(oldPath, newPath, bakPath, want)
	if err != nil {
		return fail("生成更新脚本失败")
	}
	if err := launchApplyScript(scriptPath); err != nil {
		return fail("启动更新脚本失败")
	}
	updateManager.mu.Lock()
	updateManager.status = model.AppUpdateStatus{Phase: model.AppUpdatePhaseRestarting, Version: want, Notes: "正在重启更新…"}
	persistLocked()
	st := updateManager.status
	updateManager.mu.Unlock()
	return st
}
