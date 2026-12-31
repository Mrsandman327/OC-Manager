// ============================================================
// 配置弹窗：界面外观 / Web 服务 / 快捷方式 / 常用命令 / 关于
// 依赖：core/theme.js（主题）、core/apicall.js（命令数据/版本）、
//       chat/config.js（复用现有 Web 服务输入框与状态逻辑）
// ============================================================

import { getTheme, setTheme } from '../../core/theme.js';
import { api } from '../../core/apicall.js';
import { escapeHtml, copyToClipboard, showToast, isDesktopRuntime, bindOverlayClose } from '../../core/utils.js';
import { showConfirm } from '../../core/dialog.js';
import { buttonHtml } from '../../components/button/button.js';
import { store } from '../../core/state.js';
import {
    loadFrontendWebConfigToInputs, checkFrontendWebStatus, toggleFrontendWeb, loadProxyConfigToInputs,
    checkRemoteAccessStatus, toggleRemoteAccess, resetRemoteAccess, getNetworkConfigForUpdateProxy,
    setFrontendAutoStartPrefs,
} from '../../pages/chat/config.js';

const $ = (sel) => document.querySelector(sel);
const $$ = (sel) => Array.from(document.querySelectorAll(sel));

let configCommands = null;
let configCommandsLoading = false;
let configCommandsError = '';
let configCmdTab = 'cli';
let configApiDoc = null;
let configApiDocLoading = false;
let configApiDocError = '';
let aboutVersionLoaded = false;
let aboutVersionLoading = false;

function renderThemeSelection() {
    const theme = getTheme();
    $$('.cfg-theme-card').forEach(card => {
        card.classList.toggle('selected', card.dataset.cfgTheme === theme);
    });
}

function switchSection(name) {
    // Web 端（浏览器/手机访问）不能配置页面 Web 服务，禁止切入该分区
    if (name === 'web' && !isDesktopRuntime()) name = 'appearance';
    $$('.cfg-nav-item').forEach(item => item.classList.toggle('active', item.dataset.cfgSection === name));
    $$('.cfg-section').forEach(sec => sec.classList.toggle('active', sec.dataset.cfgSection === name));
    const scroll = $('.cfg-scroll');
    if (scroll) scroll.scrollTop = 0;

    if (name === 'network') {
        loadProxyConfigToInputs().catch(() => {});
    } else if (name === 'web') {
        loadFrontendWebConfigToInputs().then(() => checkFrontendWebStatus()).then(() => {
            refreshWebOpen();
            syncWebSwitch();
            checkRemoteAccessStatus();
        });
    } else if (name === 'commands') {
        loadConfigCommands();
    } else if (name === 'about') {
        loadAboutVersion();
        loadAppUpdateStatus();
    } else if (name === 'storage') {
        loadStorageUsage();
    }
}

function refreshWebOpen() {
    const btn = $('#cfgWebOpen');
    const link = $('#frontendWebUrl');
    if (!btn || !link) return;
    const href = link.getAttribute('href') || '';
    btn.disabled = !/^https?:/i.test(href);
}

function syncWebSwitch() {
    const sw = $('#cfgWebSwitch');
    if (sw) sw.checked = !!store.frontendWebRunning;
}

function openConfigPanel(section) {
    const overlay = $('#configOverlay');
    const nav = $('#navConfig');
    if (!overlay) return;
    overlay.style.display = 'flex';
    nav?.classList.add('active');
    nav?.setAttribute('aria-expanded', 'true');
    renderThemeSelection();
    loadAboutVersion();
    // 每次打开都重新进入当前分区：网络分区需要重新读取 webRunning，
    // 否则上次留下的只读状态会一直保留。
    const activeItem = document.querySelector('.cfg-nav-item.active');
    const target = section || (activeItem && activeItem.dataset.cfgSection) || 'appearance';
    switchSection(target);
    $('#cfgClose')?.focus();
}

function closeConfigPanel() {
    const overlay = $('#configOverlay');
    const nav = $('#navConfig');
    if (!overlay) return;
    overlay.style.display = 'none';
    nav?.classList.remove('active');
    nav?.setAttribute('aria-expanded', 'false');
    nav?.focus();
}

async function loadAboutVersion() {
    if (aboutVersionLoaded || aboutVersionLoading) return;
    aboutVersionLoading = true;
    try {
        const version = await api.GetAppVersion();
        if (typeof version !== 'string' && typeof version !== 'number') return;
        const text = String(version).trim();
        if (!text) return;
        aboutVersionLoaded = true;
        const label = 'v' + text;
        const about = $('#cfgAboutVersion');
        const row = $('#cfgAboutVersionRow');
        const footer = $('#cfgFooterVersion');
        if (about) about.textContent = label;
        if (row) row.textContent = label;
        if (footer) footer.textContent = label;
    } catch (_) {
        // 保留 HTML 中的兜底版本号
    } finally {
        aboutVersionLoading = false;
    }
}

// ============================
// OC Manager 客户端更新（GitHub Releases 公开仓库）
// ============================
// 流程：
//   检查更新 → 发现新版本 → 后台下载（轮询进度）→ 已就绪 → 立即重启更新：
//   后端生成替换脚本并退出进程，脚本等进程退出后替换可执行文件并启动新版本。
// 仅重启 OC Manager 进程，独立运行的 OpenCode 服务不受影响，新实例会自动重连。

let appUpdateTimer = null;       // 下载中轮询定时器（单例，进入关于页/取消时清理）
let appUpdateSpeedText = '';     // 最近一次估算的下载速度文案
let appUpdateLastSample = { bytes: 0, ts: 0 }; // 速度采样（上次字节数 + 时间戳）
let appUpdateFoundInfo = null;   // 最近一次检查到的新版本信息（切分区回来时重新展示横幅）

function appUpdateBannerEl() {
    return $('#appUpdateBanner');
}

/** 更新错误文案兜底精简：压缩空白并截断到 120 字，避免超长内容撑破横幅 */
function shortAppUpdateError(msg) {
    const text = String(msg || '未知错误').replace(/\s+/g, ' ').trim();
    return text.length > 120 ? text.slice(0, 120) + '…' : text;
}

/** 字节数 → 可读 MB 文案 */
function mbText(bytes) {
    if (!bytes || bytes <= 0) return '0 MB';
    return (bytes / (1024 * 1024)).toFixed(1) + ' MB';
}

function stopAppUpdatePolling() {
    if (appUpdateTimer) {
        clearTimeout(appUpdateTimer);
        appUpdateTimer = null;
    }
}

/** 「检查更新」按钮忙碌态（oc-button 支持 disabled 属性与 light DOM 文本替换） */
function setCheckAppUpdateBusy(busy) {
    const btn = $('#btnCheckAppUpdate');
    if (!btn) return;
    btn.disabled = busy;
    btn.textContent = busy ? '检测中…' : '检查更新';
}

function hideAppUpdateBanner() {
    const el = appUpdateBannerEl();
    if (!el) return;
    el.style.display = 'none';
    el.innerHTML = '';
    delete el.dataset.kind;
}

function bindAppUpdateBtn(id, fn) {
    const el = document.getElementById(id);
    if (el) el.addEventListener('click', fn);
}

/** 用最近两次采样估算下载速度（同一轮下载内累积） */
function calcAppUpdateSpeed(downloaded) {
    const now = Date.now();
    const last = appUpdateLastSample;
    if (last.ts > 0 && now > last.ts && downloaded >= last.bytes) {
        const bps = (downloaded - last.bytes) / ((now - last.ts) / 1000);
        if (bps > 0) appUpdateSpeedText = mbText(bps) + '/s';
    }
    appUpdateLastSample = { bytes: downloaded, ts: now };
}

/** 仅刷新下载进度数字（不重建整个横幅，避免闪烁） */
function updateAppDownloadNumbers(data) {
    const downloaded = data.downloaded || 0;
    const total = data.total || 0;
    const pctEl = document.getElementById('appUpdateDlPct');
    const fillEl = document.getElementById('appUpdateDlFill');
    const sizeEl = document.getElementById('appUpdateDlSize');
    const speedEl = document.getElementById('appUpdateDlSpeed');
    if (total > 0) {
        const pct = Math.min(100, Math.floor(downloaded / total * 100));
        if (pctEl) pctEl.textContent = ' … ' + pct + '%';
        if (fillEl) fillEl.style.width = pct + '%';
        if (sizeEl) sizeEl.textContent = mbText(downloaded) + ' / ' + mbText(total);
    } else {
        // 服务端/代理未给 Content-Length 时只显示已下载量，不显示错误的 0%
        if (pctEl) pctEl.textContent = ' …';
        if (fillEl) fillEl.style.width = '0%';
        if (sizeEl) sizeEl.textContent = '已下载 ' + mbText(downloaded);
    }
    if (speedEl && appUpdateSpeedText) speedEl.textContent = appUpdateSpeedText;
}

/** 渲染客户端更新横幅（复用服务面板 opencode 更新的 .oc-update-banner 样式） */
function renderAppUpdateBanner(kind, data) {
    const el = appUpdateBannerEl();
    if (!el) return;
    data = data || {};
    if (kind === 'hidden') {
        hideAppUpdateBanner();
        return;
    }
    el.style.display = 'block';
    const ver = '<b class="oc-update-ver">v' + escapeHtml(data.version || '') + '</b>';
    // 下载中同状态只做增量更新（整块重建会闪烁）
    if (el.dataset.kind === kind && kind === 'downloading') {
        updateAppDownloadNumbers(data);
        return;
    }
    el.dataset.kind = kind;
    if (kind === 'found') {
        el.className = 'oc-update-banner found';
        el.innerHTML = '<div class="oc-update-line1"><span class="oc-update-ic"><svg class="i" aria-hidden="true"><use href="#i-sparkle"></use></svg></span>'
            + '<span class="oc-update-grow">发现新版本 ' + ver + '</span>'
            + buttonHtml({ label: '后台下载', className: 'oc-update-btn', id: 'appUpdateDownloadBtn', variant: 'primary' }) + '</div>'
            + (data.notes
                ? '<div class="oc-update-line2">' + escapeHtml(String(data.notes).slice(0, 300)) + '</div>'
                : '<div class="oc-update-line2">下载完成后可选择立即重启更新。</div>');
        bindAppUpdateBtn('appUpdateDownloadBtn', function () { startAppUpdateDownload(data.version); });
        return;
    }
    if (kind === 'downloading') {
        el.className = 'oc-update-banner downloading';
        el.innerHTML = '<div class="oc-update-line1">'
            + '<span class="oc-update-grow">正在后台下载 ' + ver + '<span id="appUpdateDlPct"> … 0%</span></span>'
            + '<a href="javascript:void(0)" class="oc-version-check-btn" id="appUpdateCancelBtn">取消下载</a></div>'
            + '<div class="oc-update-mini-bar"><div class="oc-update-mini-fill" id="appUpdateDlFill" style="width:0%"></div></div>'
            + '<div class="oc-update-meta"><span id="appUpdateDlSize">0 MB / 0 MB</span><span id="appUpdateDlSpeed"></span></div>'
            + '<div class="oc-update-line2">可以继续使用其他功能，下载完成后会通知你。</div>';
        bindAppUpdateBtn('appUpdateCancelBtn', cancelAppUpdateDownload);
        updateAppDownloadNumbers(data);
        return;
    }
    if (kind === 'ready') {
        el.className = 'oc-update-banner ready';
        el.innerHTML = '<div class="oc-update-line1"><span class="oc-update-ic ok"><svg class="i" aria-hidden="true"><use href="#i-check"></use></svg></span>'
            + '<span class="oc-update-grow">' + ver + ' 已下载并准备就绪</span>'
            + buttonHtml({ label: '立即重启更新', className: 'oc-update-btn', id: 'appUpdateApplyBtn', variant: 'primary' }) + '</div>'
            + '<div class="oc-update-line2">将重启 OC Manager 完成更新（约几秒）；正在运行的 OpenCode 服务不受影响。</div>';
        bindAppUpdateBtn('appUpdateApplyBtn', applyAppUpdate);
        return;
    }
    if (kind === 'failed') {
        el.className = 'oc-update-banner failed';
        el.innerHTML = '<div class="oc-update-line1"><span class="oc-update-ic err"><svg class="i" aria-hidden="true"><use href="#i-alert"></use></svg></span>'
            + '<span class="oc-update-grow">更新失败：' + escapeHtml(shortAppUpdateError(data.error)) + '</span></div>';
        return;
    }
    if (kind === 'restarting') {
        el.className = 'oc-update-banner downloading';
        el.innerHTML = '<div class="oc-update-line1"><span class="oc-update-grow">正在重启更新' + (data.version ? ' ' + ver : '') + '…</span></div>'
            + '<div class="oc-update-line2">OC Manager 即将自动重启完成更新，页面会短暂断开。</div>';
        return;
    }
}

/** 按后端状态切换横幅/轮询：downloading 继续轮询，就绪/失败/重启中停止轮询 */
function handleAppUpdateStatus(st) {
    st = st || {};
    const phase = st.phase || 'idle';
    if (phase === 'downloading') {
        calcAppUpdateSpeed(st.downloaded || 0);
        renderAppUpdateBanner('downloading', st);
        stopAppUpdatePolling();
        appUpdateTimer = setTimeout(pollAppUpdateOnce, 800);
        return;
    }
    stopAppUpdatePolling();
    if (phase === 'ready') {
        renderAppUpdateBanner('ready', st);
    } else if (phase === 'failed') {
        renderAppUpdateBanner('failed', st);
    } else if (phase === 'applying' || phase === 'restarting') {
        renderAppUpdateBanner('restarting', st);
    } else if (appUpdateFoundInfo) {
        // 后端空闲但前端记得刚查到的新版本（例如切到别的分区再回来）：恢复“发现新版本”横幅
        renderAppUpdateBanner('found', appUpdateFoundInfo);
    } else {
        hideAppUpdateBanner();
    }
}

async function pollAppUpdateOnce() {
    appUpdateTimer = null;
    let st = null;
    try {
        st = await api.GetAppUpdateStatus();
    } catch (_) {
        // 重启过程中连接断开：停止轮询（刷新页面后重新进入关于页会恢复状态）
        return;
    }
    handleAppUpdateStatus(st);
}

/** 进入关于分区时恢复更新状态（下载中继续轮询；就绪/失败展示横幅） */
async function loadAppUpdateStatus() {
    let st = null;
    try {
        st = await api.GetAppUpdateStatus();
    } catch (_) {
        return;
    }
    handleAppUpdateStatus(st);
}

async function checkAppUpdate() {
    setCheckAppUpdateBusy(true);
    try {
        const res = (await api.CheckAppUpdate(getNetworkConfigForUpdateProxy())) || {};
        if (res.error) {
            showToast(shortAppUpdateError(res.error), 'error');
            return;
        }
        if (res.isLatest) {
            appUpdateFoundInfo = null;
            showToast('已是最新版本', 'success');
            hideAppUpdateBanner();
            return;
        }
        if (!res.latestVersion) {
            showToast('版本检测失败', 'error');
            return;
        }
        appUpdateFoundInfo = { version: res.latestVersion, notes: res.notes || '' };
        renderAppUpdateBanner('found', appUpdateFoundInfo);
    } catch (_) {
        showToast('版本检测失败', 'error');
    } finally {
        setCheckAppUpdateBusy(false);
    }
}

async function startAppUpdateDownload(version) {
    if (!version) return;
    appUpdateLastSample = { bytes: 0, ts: 0 };
    appUpdateSpeedText = '';
    let st = null;
    try {
        st = await api.StartAppUpdate(version, getNetworkConfigForUpdateProxy());
    } catch (_) {
        showToast('启动下载失败', 'error');
        return;
    }
    handleAppUpdateStatus(st);
}

async function cancelAppUpdateDownload() {
    stopAppUpdatePolling();
    try {
        await api.CancelAppUpdate();
    } catch (_) { /* 忽略取消失败 */ }
    hideAppUpdateBanner();
}

async function applyAppUpdate() {
    stopAppUpdatePolling();
    // 先展示“重启中”，后端返回失败时再覆盖为失败横幅；
    // Web 端重启瞬间请求可能被断开，catch 属正常现象。
    renderAppUpdateBanner('restarting', {});
    try {
        const st = await api.ApplyAppUpdate();
        if (st && st.phase === 'failed') {
            renderAppUpdateBanner('failed', st);
            return;
        }
        if (st && st.phase === 'restarting') {
            renderAppUpdateBanner('restarting', st);
            if (!isDesktopRuntime()) {
                showToast('正在重启更新；若通过浏览器访问，重启后请在桌面端重新开启 Web 服务', 'info');
            }
        }
    } catch (_) {
        // Web 端重启时连接断开，保留“重启中”提示并告知如何恢复浏览器访问
        if (!isDesktopRuntime()) {
            showToast('正在重启更新；若通过浏览器访问，重启后请在桌面端重新开启 Web 服务', 'info');
        }
    }
}

function commandName(cmd, isTui) {
    const name = String(cmd.name || '').trim();
    if (!name) return '';
    if (isTui) return name;
    return name.startsWith('opencode ') ? name : 'opencode ' + name;
}

function renderConfigCommands() {
    const box = $('#cfgCmdList');
    if (!box) return;

    if (configCmdTab === 'api') {
        if (configApiDocLoading) {
            box.innerHTML = '<div class="cfg-empty">正在加载 API 文档…</div>';
            return;
        }
        if (configApiDocError) {
            box.innerHTML = '<div class="cfg-empty">' + escapeHtml(configApiDocError) + '</div>';
            return;
        }
        if (!configApiDoc) {
            loadConfigApiDocs();
            box.innerHTML = '<div class="cfg-empty">正在加载 API 文档…</div>';
            return;
        }

        const entries = [];
        const paths = (configApiDoc && configApiDoc.paths) || {};
        Object.entries(paths).forEach(([path, methods]) => {
            Object.entries(methods || {}).forEach(([method, detail]) => {
                if (method === 'parameters' || !detail || typeof detail !== 'object') return;
                const upper = method.toUpperCase();
                if (!['GET', 'POST', 'PUT', 'PATCH', 'DELETE', 'HEAD', 'OPTIONS'].includes(upper)) return;
                entries.push({
                    method: upper,
                    path,
                    desc: String(detail.summary || detail.description || detail.operationId || '').trim(),
                });
            });
        });

        box.innerHTML = entries.map(row =>
            '<div class="cfg-cmd-row">' +
                '<div class="cfg-cmd-main">' +
                    '<div class="cfg-cmd-name"><span class="cfg-method ' + row.method.toLowerCase() + '">' + row.method + '</span><code>' + escapeHtml(row.path) + '</code></div>' +
                    (row.desc ? '<div class="cfg-cmd-desc">' + escapeHtml(row.desc) + '</div>' : '') +
                '</div>' +
                '<oc-button variant="secondary" size="sm" class="cfg-copy-btn" data-copy="' + escapeHtml(row.method + ' ' + row.path) + '">复制</oc-button>' +
            '</div>'
        ).join('') || '<div class="cfg-empty">接口文档为空</div>';
        return;
    }

    if (configCommandsLoading) {
        box.innerHTML = '<div class="cfg-empty">正在加载命令…</div>';
        return;
    }
    if (configCommandsError) {
        box.innerHTML = '<div class="cfg-empty">' + escapeHtml(configCommandsError) + '</div>';
        return;
    }
    if (!Array.isArray(configCommands)) {
        box.innerHTML = '<div class="cfg-empty">打开后加载命令…</div>';
        return;
    }

    const isTui = configCmdTab === 'tui';
    const groups = configCommands.filter(group => !!group.isTui === isTui);
    let html = '';
    groups.forEach(group => {
        const cmds = Array.isArray(group.cmds) ? group.cmds : [];
        if (!cmds.length) return;
        html += '<div class="cfg-cmd-group-title">' + escapeHtml(group.title || '') + '</div>';
        cmds.forEach(cmd => {
            const name = commandName(cmd, isTui);
            if (!name) return;
            const desc = String(cmd.desc || '').trim();
            const options = String(cmd.options || '').trim();
            html += '<div class="cfg-cmd-row">' +
                '<div class="cfg-cmd-main">' +
                    '<div class="cfg-cmd-name"><code>' + escapeHtml(name) + '</code></div>' +
                    (desc ? '<div class="cfg-cmd-desc">' + escapeHtml(desc) + '</div>' : '') +
                    (options ? '<div class="cfg-cmd-opt">' + (isTui ? '快捷键：' : '参数：') + escapeHtml(options) + '</div>' : '') +
                '</div>' +
                '<oc-button variant="secondary" size="sm" class="cfg-copy-btn" data-copy="' + escapeHtml(name) + '">复制</oc-button>' +
            '</div>';
        });
    });
    box.innerHTML = html || '<div class="cfg-empty">暂无命令</div>';
}

async function loadConfigApiDocs() {
    if (configApiDocLoading || configApiDoc) {
        renderConfigCommands();
        return;
    }
    configApiDocLoading = true;
    configApiDocError = '';
    renderConfigCommands();
    try {
        const data = await api.OpenCodeCall('GET', '/openapi.json');
        configApiDoc = data || null;
        if (!configApiDoc) configApiDocError = '未获取到 API 文档';
    } catch (e) {
        configApiDocError = '加载 API 文档失败：' + (e && e.message ? e.message : '未知错误');
    } finally {
        configApiDocLoading = false;
        renderConfigCommands();
    }
}

async function loadConfigCommands() {
    if (configCommands || configCommandsLoading) {
        renderConfigCommands();
        return;
    }
    configCommandsLoading = true;
    configCommandsError = '';
    renderConfigCommands();
    try {
        const data = await api.GetCommands();
        configCommands = Array.isArray(data) ? data : [];
    } catch (e) {
        configCommandsError = '加载命令失败：' + (e && e.message ? e.message : '未知错误');
    } finally {
        configCommandsLoading = false;
        renderConfigCommands();
    }
}

export function initConfigPanel() {
    const overlay = $('#configOverlay');
    const nav = $('#navConfig');
    if (!overlay || !nav) return;

    // Web 端不能配置页面 Web 服务：隐藏对应的导航项与配置分区
    if (!isDesktopRuntime()) {
        $('.cfg-nav-item[data-cfg-section="web"]')?.style.setProperty('display', 'none');
        $('.cfg-section[data-cfg-section="web"]')?.style.setProperty('display', 'none');
    }

    nav.addEventListener('click', () => openConfigPanel());
    nav.addEventListener('keydown', (e) => {
        if (e.key === 'Enter' || e.key === ' ') {
            e.preventDefault();
            openConfigPanel();
        }
    });

    $('#cfgClose')?.addEventListener('click', closeConfigPanel);
    $('#btnCheckAppUpdate')?.addEventListener('click', checkAppUpdate);
    // 遮罩关闭：必须按下和松开都在遮罩上才关闭，避免在弹窗内按下、拖到外面松开导致误关
    bindOverlayClose(overlay, closeConfigPanel);

    $$('.cfg-nav-item').forEach(item => {
        item.addEventListener('click', () => switchSection(item.dataset.cfgSection));
    });

    $$('.cfg-theme-card').forEach(card => {
        card.addEventListener('click', () => {
            setTheme(card.dataset.cfgTheme);
            renderThemeSelection();
        });
    });

    $('#cfgWebOpen')?.addEventListener('click', async () => {
        const link = $('#frontendWebUrl');
        const href = link?.getAttribute('href') || '';
        if (!/^https?:/i.test(href)) return;
        // 桌面端交给 Go 用系统默认浏览器打开；浏览器预览模式回退到新标签页
        try {
            await api.OpenURL(href);
        } catch (_) {
            window.open(href, '_blank');
        }
    });

    $('#cfgWebSwitch')?.addEventListener('change', async (e) => {
        const desired = e.target.checked;
        if (desired === !!store.frontendWebRunning) {
            syncWebSwitch();
            return;
        }
        const sw = e.target;
        sw.disabled = true;
        try {
            await toggleFrontendWeb();
            await checkRemoteAccessStatus();
        } finally {
            sw.disabled = false;
            refreshWebOpen();
            syncWebSwitch();
        }
    });

    $('#cfgRemoteSwitch')?.addEventListener('change', async (e) => {
        const sw = e.target;
        sw.disabled = true;
        try {
            await toggleRemoteAccess();
        } finally {
            sw.disabled = false;
            // 以 store 中的实际状态校正开关（启动失败时保持关闭）
            sw.checked = !!store.frontendRemoteRunning;
        }
    });

    // 「应用启动时自动启动」偏好复选框：只保存偏好，不立即启停当前服务
    $('#cfgWebAutoStart')?.addEventListener('change', (e) => {
        const checked = (e.detail && typeof e.detail.checked === 'boolean') ? e.detail.checked : !!e.target.checked;
        setFrontendAutoStartPrefs({ autoStartWeb: checked });
    });
    $('#cfgRemoteAutoStart')?.addEventListener('change', (e) => {
        const checked = (e.detail && typeof e.detail.checked === 'boolean') ? e.detail.checked : !!e.target.checked;
        setFrontendAutoStartPrefs({ autoStartRemote: checked });
    });

    $('#btnResetRemoteAccess')?.addEventListener('click', async () => {
        const ok = await showConfirm({
            title: '重置隧道',
            message: '将删除当前远程隧道身份并重新申请，已连接的远程设备会断开。',
            okText: '重置',
            cancelText: '取消'
        });
        if (!ok) return;
        await resetRemoteAccess();
    });

    // 启停逻辑完成后由 renderFrontendWebStatus 派发状态事件，统一同步开关与按钮
    window.addEventListener('oc-frontend-web-status', () => {
        refreshWebOpen();
        syncWebSwitch();
    });

    $$('.cfg-cmd-tab').forEach(tab => {
        tab.addEventListener('click', () => {
            configCmdTab = tab.dataset.cfgTab;
            $$('.cfg-cmd-tab').forEach(t => t.classList.toggle('active', t === tab));
            if (configCmdTab === 'api' && !configApiDoc) {
                loadConfigApiDocs();
            } else {
                renderConfigCommands();
            }
        });
    });

    $('#cfgCmdList')?.addEventListener('click', async (e) => {
        const btn = e.target.closest('.cfg-copy-btn');
        if (!btn) return;
        const text = btn.dataset.copy || '';
        if (!text) return;
        // 复制统一走 core/utils.js 的 copyToClipboard（成功 resolve / 失败 reject）
        let ok = false;
        try {
            await copyToClipboard(text);
            ok = true;
        } catch (_) {
            // 复制失败：按钮显示「复制失败」
        }
        const old = btn.textContent;
        btn.textContent = ok ? '已复制' : '复制失败';
        btn.classList.toggle('copied', ok);
        setTimeout(() => {
            btn.textContent = old;
            btn.classList.remove('copied');
        }, 1200);
    });

    document.addEventListener('keydown', (e) => {
        if (e.key === 'Escape' && overlay.style.display !== 'none') {
            closeConfigPanel();
        }
    });

    // 主题可能由其他地方（如旧的全局按钮）变更，打开配置时重新同步
    $('#btnStorageRefresh')?.addEventListener('click', () => loadStorageUsage());
    $('#btnStorageClean')?.addEventListener('click', () => cleanStorage());
    $('#storageList')?.addEventListener('click', (e) => {
        const btn = e.target.closest('.storage-clean-btn');
        if (!btn) return;
        const key = btn.dataset.key;
        const label = btn.dataset.label || '';
        const bytes = Number(btn.dataset.bytes) || 0;
        if (key) cleanStorageKeys([key], '清理' + label, bytes);
    });
    renderThemeSelection();
}

// 模块加载时初始化（DOM 已就绪）

// ===== 存储统计与清理 =====
let storageUsage = null;
let storageLoading = false;

function formatBytes(bytes) {
    if (!bytes) return '0 B';
    const units = ['B', 'KB', 'MB', 'GB'];
    let v = bytes;
    let i = 0;
    while (v >= 1024 && i < units.length - 1) {
        v /= 1024;
        i++;
    }
    return (i === 0 ? v.toFixed(0) : v.toFixed(1)) + ' ' + units[i];
}

async function loadStorageUsage() {
    if (storageLoading) return;
    storageLoading = true;
    const summary = $('#storageSummary');
    if (summary) summary.textContent = '正在统计…';
    try {
        const data = await api.GetStorageUsage();
        storageUsage = data;
        renderStorage(data);
    } catch (err) {
        if (summary) summary.textContent = '统计失败：' + ((err && err.message) || err);
    } finally {
        storageLoading = false;
    }
}

function renderStorage(data) {
    const summary = $('#storageSummary');
    const list = $('#storageList');
    if (!summary || !list) return;
    const items = data.items || [];
    summary.innerHTML =
        '<span>合计 <strong>' + formatBytes(data.total) + '</strong></span>' +
        '<span class="storage-reclaim">可回收 <strong>' + formatBytes(data.reclaimable) + '</strong></span>';
    list.innerHTML = items.map(it => {
        const tag = it.cleanable
            ? '<span class="storage-tag ok">可清理</span>'
            : '<span class="storage-tag">保留</span>';
        const action = it.cleanable && it.bytes > 0
            ? '<button type="button" class="storage-clean-btn" data-key="' + it.key + '" data-label="' + escapeHtml(it.label) + '" data-bytes="' + it.bytes + '">清理</button>'
            : '';
        return '<div class="storage-row' + (it.cleanable ? ' cleanable' : '') + '">' +
            '<div class="storage-main"><span class="storage-name">' + escapeHtml(it.label) + tag + '</span>' +
            '<span class="storage-note">' + escapeHtml(it.note || '') + '</span></div>' +
            '<span class="storage-size">' + formatBytes(it.bytes) + '</span>' +
            action +
            '</div>';
    }).join('');
}

async function cleanStorageKeys(keys, title, bytes) {
    if (!keys || !keys.length) {
        showToast('没有可清理的内容', 'info');
        return;
    }
    const ok = await showConfirm({
        title: title || '清理',
        message: '将释放约 ' + formatBytes(bytes || 0) +
            '。缓存会在下次使用时重新下载，日志与备份删除后不可恢复。',
        confirmText: '清理',
        cancelText: '取消'
    });
    if (!ok) return;
    try {
        const results = await api.ClearStorage(keys);
        const freed = results.reduce((s, r) => s + (r.freed || 0), 0);
        const failed = results.reduce((s, r) => s + ((r.failed && r.failed.length) || 0), 0);
        showToast('已释放 ' + formatBytes(freed) + (failed ? '，' + failed + ' 个文件未能删除' : ''), failed ? 'error' : 'success');
        storageUsage = null;
        loadStorageUsage();
    } catch (err) {
        showToast('清理失败：' + ((err && err.message) || err), 'error');
    }
}

async function cleanStorage() {
    const data = storageUsage;
    if (!data) return;
    const keys = (data.items || []).filter(it => it.cleanable && it.bytes > 0).map(it => it.key);
    await cleanStorageKeys(keys, '清理可回收项', data.reclaimable);
}

initConfigPanel();

// 供工具栏 WEB 服务按钮直接打开到对应分区
export { openConfigPanel };
