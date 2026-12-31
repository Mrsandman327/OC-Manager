// ============================================================
// chat-config.js — 网络配置 & Web 服务配置
// 依赖：core/state.js（FRONTEND_WEB_CONFIG_KEY, frontendWebRunning, frontendWebURL, webRunning）、
//       core/theme.js（NETWORK_CONFIG_KEY）、core/utils.js（showToast）、core/apicall.js（api）
// ============================================================

import { NETWORK_CONFIG_KEY } from '../../core/theme.js';
import { FRONTEND_WEB_CONFIG_KEY, store } from '../../core/state.js';
import { showToast, showApiError, copyToClipboard, isDesktopRuntime } from '../../core/utils.js';
import { api } from '../../core/apicall.js';

// ============================
// 网络配置 — localStorage 读写
// ============================

/** 绑定密码输入框的明文显示/隐藏按钮（网络配置「服务访问口令」与 Web 服务「访问密码」共用）。
 *  每次调用都会把输入框重置回密文状态并同步按钮外观；按钮元素不存在时返回 null。 */
function bindPasswordToggle(inputId, toggleId, labels) {
    const inputEl = document.getElementById(inputId);
    const btnEl = document.getElementById(toggleId);
    if (!btnEl) return null;
    const showTitle = (labels && labels.show) || '显示密码';
    const hideTitle = (labels && labels.hide) || '隐藏密码';
    // 每次加载都回到隐藏态，避免上次打开时留下的明文状态
    if (inputEl) inputEl.type = 'password';
    btnEl.classList.remove('is-visible');
    btnEl.title = showTitle;
    btnEl.setAttribute('aria-label', showTitle);
    btnEl.setAttribute('aria-pressed', 'false');
    if (!btnEl.dataset.bound) {
        btnEl.dataset.bound = '1';
        btnEl.addEventListener('click', function () {
            const target = document.getElementById(inputId);
            if (!target) return;
            const show = target.type === 'password';
            target.type = show ? 'text' : 'password';
            btnEl.classList.toggle('is-visible', show);
            btnEl.title = show ? hideTitle : showTitle;
            btnEl.setAttribute('aria-label', show ? hideTitle : showTitle);
            btnEl.setAttribute('aria-pressed', show ? 'true' : 'false');
        });
    }
    return btnEl;
}

/** 端口归一化：非法值（空 / 0 / 非数字 / 超范围）一律回退默认，避免界面显示 0 或 NaN。
 *  背景：用户反馈"端口没保存、每次打开显示 0"——存进去的可能是 0/空串这类无效值，
 *  这里统一在读取时纠正，写入时也用它把关。 */
function normalizePort(value, fallback) {
    const n = parseInt(String(value === undefined || value === null ? '' : value).trim(), 10);
    if (!Number.isFinite(n) || n <= 0 || n > 65535) return fallback;
    return String(n);
}

/** 网络配置默认值（同时决定 readStore 读取的字段白名单与顺序） */
const NETWORK_CONFIG_DEFAULTS = {
    serviceHost: '127.0.0.1',
    servicePort: '49374',
    servicePassword: '12345678',
    proxyEnabled: false,
    proxyHost: '127.0.0.1',
    proxyPort: '7897',
    noProxy: '',
    // 自定义环境变量列表 [{key, value}]：启动服务时注入 OpenCode 进程环境
    userEnv: [],
};

/** 页面 Web 服务配置默认值（默认监听 0.0.0.0：所有网卡可访问；访问链接另显示可用 IP） */
const FRONTEND_WEB_DEFAULTS = {
    host: '0.0.0.0',
    port: '8081',
    password: '',
    // 启动应用时是否自动启动 Web 服务 / 远程访问
    autoStartWeb: false,
    autoStartRemote: false,
};

/** 读取 localStorage 中的 JSON 配置并补齐默认值。
 *  - 内容缺失 / JSON 损坏 / 非对象：全部使用默认值；
 *  - 字段缺失、null、空串：回退默认值（false、0 等有效值保留，供迁移逻辑判断）；
 *  - trimFields 指定的字段统一转字符串并去除首尾空白。
 *  @param {string} key localStorage 键
 *  @param {Object} defaults 默认值表（同时决定返回的字段集合）
 *  @param {string[]} [trimFields] 需要 trim 的字符串字段名
 *  @returns {Object} 补齐后的配置对象
 */
function readStore(key, defaults, trimFields) {
    const trims = trimFields || [];
    let saved = {};
    try {
        const parsed = JSON.parse(localStorage.getItem(key) || '{}');
        saved = (parsed && typeof parsed === 'object') ? parsed : {};
    } catch (_) {
        saved = {}; // 内容损坏时按默认值处理（与旧实现一致）
    }
    const result = {};
    Object.keys(defaults).forEach(function (field) {
        let value = saved[field];
        if (value === undefined || value === null || value === '') value = defaults[field];
        result[field] = trims.indexOf(field) >= 0 ? String(value).trim() : value;
    });
    return result;
}

/** 写入 localStorage：trimFields 指定的字段统一转字符串并 trim；返回实际写入的对象。 */
function writeStore(key, value, trimFields) {
    const trims = trimFields || [];
    const next = {};
    Object.keys(value || {}).forEach(function (field) {
        const raw = value[field];
        next[field] = trims.indexOf(field) >= 0 ? String(raw == null ? '' : raw).trim() : raw;
    });
    localStorage.setItem(key, JSON.stringify(next));
    return next;
}

/** 当前激活工作区网络配置缓存（按工作区维度：本机从本机后端读取，远端从远端后端读取） */
let activeNetworkConfigCache = null;
let activeNetworkConfigWorkspace = '';
let activeNetworkConfigLoading = null;

function activeWorkspaceId() {
    return store.activeWorkspaceId || 'local';
}

function cloneNetworkConfig(cfg) {
    return {
        serviceHost: cfg.serviceHost,
        servicePort: cfg.servicePort,
        servicePassword: cfg.servicePassword,
        proxyEnabled: !!cfg.proxyEnabled,
        proxyHost: cfg.proxyHost,
        proxyPort: cfg.proxyPort,
        noProxy: cfg.noProxy || '',
        userEnv: normalizeUserEnvList(cfg.userEnv),
    };
}

/** 规范化网络配置（默认值/端口校验/用户环境变量），兼容后端返回与旧 localStorage 数据 */
function normalizeNetworkConfig(raw) {
    const src = (raw && typeof raw === 'object') ? raw : {};
    const val = function(field) {
        const v = src[field];
        return (v === undefined || v === null || v === '') ? NETWORK_CONFIG_DEFAULTS[field] : v;
    };
    const rawPort = String(val('servicePort')).trim();
    // 迁移：老版本（v1）用 servicePort === '0' 表示「随机端口」，统一按默认端口处理
    const migratedPort = rawPort === '0' ? '' : rawPort;
    const rawProxyPort = String(val('proxyPort')).trim();
    return {
        serviceHost: String(val('serviceHost')).trim(),
        servicePort: normalizePort(migratedPort, '49374'),
        servicePassword: String(val('servicePassword')).trim(),
        proxyEnabled: !!val('proxyEnabled'),
        proxyHost: String(val('proxyHost')).trim(),
        proxyPort: normalizePort(rawProxyPort, '7897'),
        noProxy: String(src.noProxy == null ? '' : src.noProxy).trim(),
        userEnv: normalizeUserEnvList(src.userEnv),
    };
}

/** 从 localStorage 读取本机旧网络配置（首次迁移来源，或后端配置尚未加载时的本机回退） */
function readLocalNetworkConfig() {
    const saved = readStore(NETWORK_CONFIG_KEY, NETWORK_CONFIG_DEFAULTS, [
        'serviceHost', 'servicePort', 'servicePassword', 'proxyHost', 'proxyPort', 'noProxy',
    ]);
    return normalizeNetworkConfig(saved);
}

/** 将配置写入本机 localStorage（仅本机工作区同步，兼容旧逻辑与其他读取点） */
function writeLocalNetworkConfig(config) {
    return writeStore(NETWORK_CONFIG_KEY, {
        serviceHost: config.serviceHost || '127.0.0.1',
        servicePort: normalizePort(config.servicePort, '49374'),
        servicePassword: config.servicePassword || '12345678',
        proxyEnabled: !!config.proxyEnabled,
        proxyHost: config.proxyHost || '127.0.0.1',
        proxyPort: normalizePort(config.proxyPort, '7897'),
        noProxy: config.noProxy || '',
        userEnv: normalizeUserEnvList(config.userEnv),
    }, ['serviceHost', 'servicePort', 'servicePassword', 'proxyHost', 'proxyPort', 'noProxy']);
}

/** 获取当前工作区的代理配置（供跨端路由的更新检查/下载使用）：
 *  当前工作区配置已缓存时返回它；远端工作区尚未加载/加载失败时返回空对象，
 *  避免把本机 localStorage 里的代理误传给远端节点；仅本机工作区回退旧 localStorage。 */
export function getNetworkConfigForUpdateProxy() {
    const ws = activeWorkspaceId();
    if (activeNetworkConfigCache && activeNetworkConfigWorkspace === ws) {
        return cloneNetworkConfig(activeNetworkConfigCache);
    }
    if (ws !== 'local') return {};
    return readLocalNetworkConfig();
}

/** 获取当前工作区网络配置（同步读取缓存；仅本机工作区缓存未加载时回退 localStorage 兼容旧流程）
 *  远端工作区缓存未加载/加载失败时返回空配置，避免把本机地址/口令/代理误用于远端节点。 */
export function getNetworkConfig() {
    const ws = activeWorkspaceId();
    if (activeNetworkConfigCache && activeNetworkConfigWorkspace === ws) {
        return cloneNetworkConfig(activeNetworkConfigCache);
    }
    if (ws !== 'local') return {};
    return readLocalNetworkConfig();
}

/** 读取当前工作区节点的完整网络配置（经 WorkspaceCall 路由：本机→本机后端，远端→远端后端）。
 *  本机工作区首次没有后端配置时，把旧 localStorage 配置迁移保存到本机后端。 */
export async function loadActiveNetworkConfig(options) {
    const force = !!(options && options.force);
    const ws = activeWorkspaceId();
    if (!force && activeNetworkConfigCache && activeNetworkConfigWorkspace === ws) {
        return cloneNetworkConfig(activeNetworkConfigCache);
    }
    if (activeNetworkConfigLoading && activeNetworkConfigLoading.ws === ws) {
        return activeNetworkConfigLoading.promise;
    }
    const promise = (async function() {
        let state = await api.GetNetworkConfig();
        let cfg = normalizeNetworkConfig(state && state.config ? state.config : state);
        const initialized = !!(state && state.initialized);
        if (!initialized && ws === 'local') {
            // 首次迁移：把本机旧 localStorage 网络配置保存到本机后端文件（以后端文件为权威）
            const legacy = readLocalNetworkConfig();
            try {
                const saved = await api.SaveNetworkConfig(legacy);
                cfg = normalizeNetworkConfig(saved && saved.config ? saved.config : legacy);
            } catch (_) {
                cfg = legacy;
            }
        }
        if (activeWorkspaceId() === ws) {
            activeNetworkConfigCache = cfg;
            activeNetworkConfigWorkspace = ws;
            if (ws === 'local') writeLocalNetworkConfig(cfg);
        }
        return cloneNetworkConfig(cfg);
    })();
    activeNetworkConfigLoading = { ws: ws, promise: promise };
    try {
        return await promise;
    } finally {
        if (activeNetworkConfigLoading && activeNetworkConfigLoading.promise === promise) {
            activeNetworkConfigLoading = null;
        }
    }
}

/** 保存当前工作区节点的网络配置（本机→本机后端，远端→远端后端），成功后更新前端缓存 */
export async function saveNetworkConfig(config) {
    const ws = activeWorkspaceId();
    const next = normalizeNetworkConfig(config);
    const state = await api.SaveNetworkConfig(next);
    const saved = normalizeNetworkConfig(state && state.config ? state.config : next);
    if (activeWorkspaceId() === ws) {
        activeNetworkConfigCache = saved;
        activeNetworkConfigWorkspace = ws;
        if (ws === 'local') writeLocalNetworkConfig(saved);
    }
    return cloneNetworkConfig(saved);
}

/** 从 localStorage 读取页面 Web 服务配置（原样保留用户输入的监听地址，不做迁移/改写） */
export function getFrontendWebConfig() {
    const saved = readStore(FRONTEND_WEB_CONFIG_KEY, FRONTEND_WEB_DEFAULTS, ['host', 'port', 'password']);
    return {
        host: saved.host,
        port: normalizePort(saved.port, '8081'),
        password: saved.password || '',
        autoStartWeb: !!saved.autoStartWeb,
        autoStartRemote: !!saved.autoStartRemote,
    };
}

/** 保存页面 Web 服务配置到 localStorage */
export function saveFrontendWebConfig(config) {
    return writeStore(FRONTEND_WEB_CONFIG_KEY, {
        host: config.host || '0.0.0.0',
        port: normalizePort(config.port, '8081'),
        password: config.password || '',
        autoStartWeb: !!config.autoStartWeb,
        autoStartRemote: !!config.autoStartRemote,
    }, ['host', 'port', 'password']);
}

/** 将 Web 服务配置加载到弹窗输入框
 *  监听地址直接使用保存的配置（默认 0.0.0.0，所有网卡可访问）；
 *  点击启动后下方「访问链接」由后端返回当前可用局域网 IP 的地址。
 *  Web 端（浏览器/手机）不显示 Web 服务配置，这里直接跳过。 */
export async function loadFrontendWebConfigToInputs() {
    if (!isDesktopRuntime()) return getFrontendWebConfig();
    const hostEl = document.getElementById('frontendWebHost');
    const portEl = document.getElementById('frontendWebPort');
    const passwordEl = document.getElementById('frontendWebPassword');
    const config = getFrontendWebConfig();
    if (hostEl) {
        hostEl.value = config.host;
        hostEl.dataset.loaded = '1';
    }
    if (portEl) {
        portEl.value = config.port;
        portEl.dataset.loaded = '1';
    }
    if (passwordEl) {
        passwordEl.value = config.password || '';
        // 标记密码框已完成回填，后续输入事件才允许覆盖已保存的密码（避免启动时序把密码冲成空）
        passwordEl.dataset.loaded = '1';
    }
    // 回显「应用启动时自动启动」偏好开关
    const autoWebEl = document.getElementById('cfgWebAutoStart');
    if (autoWebEl) autoWebEl.checked = !!config.autoStartWeb;
    const autoRemoteEl = document.getElementById('cfgRemoteAutoStart');
    if (autoRemoteEl) autoRemoteEl.checked = !!config.autoStartRemote;
    // 访问密码明文显示按钮（与「服务访问口令」同一套交互；运行中也可点开查看当前密码）
    bindPasswordToggle('frontendWebPassword', 'btnToggleFrontendWebPwd', { show: '显示密码', hide: '隐藏密码' });
    // 回填后按当前运行状态同步输入框锁定状态（运行中置灰）
    syncFrontendWebInputsLocked();
    return config;
}

/** 从弹窗输入框读取并持久化 Web 服务配置 */
export function persistFrontendWebConfigFromInputs() {
    const saved = getFrontendWebConfig();
    const hostEl = document.getElementById('frontendWebHost');
    const portEl = document.getElementById('frontendWebPort');
    const passwordEl = document.getElementById('frontendWebPassword');
    // 输入框还没被 loadFrontendWebConfigToInputs 回填时（设置弹窗尚未打开过），
    // 用已保存配置，避免空输入框把保存的 host/port/password 覆盖成默认值。
    const host = (hostEl && hostEl.dataset.loaded === '1')
        ? (hostEl.value.trim() || '0.0.0.0')
        : (saved.host || '0.0.0.0');
    const port = (portEl && portEl.dataset.loaded === '1')
        ? (portEl.value.trim() || '8081')
        : (saved.port || '8081');
    const password = (passwordEl && passwordEl.dataset.loaded === '1')
        ? (passwordEl.value.trim())
        : (saved.password || '');
    // 保留自动启动偏好，避免配置 host/port/password 时被冲掉
    return saveFrontendWebConfig({
        host, port, password,
        autoStartWeb: saved.autoStartWeb,
        autoStartRemote: saved.autoStartRemote,
    });
}

/** 访问密码输入框变更：保存到本地并同步给后端（运行中输入框已置灰，不会触发此事件）。 */
export async function persistFrontendWebPasswordFromInput() {
    if (!isDesktopRuntime()) return;
    const config = persistFrontendWebConfigFromInputs();
    try {
        await api.SetFrontendWebPassword(config.password || '');
    } catch (e) {
        showApiError('保存访问密码失败: ', e);
    }
}

/** 复制页面 Web 服务访问地址到剪贴板 */
export async function copyFrontendWebUrl() {
    const url = store.frontendWebURL;
    if (!url) {
        showToast('当前没有可复制的访问地址', 'warning');
        return;
    }
    try {
        await copyToClipboard(url);
        showToast('访问地址已复制', 'success');
    } catch (e) {
        showApiError('复制失败: ', e);
    }
}


/** 复制远程访问隧道地址到剪贴板 */
export async function copyRemoteAccessUrl() {
    const url = store.frontendRemoteURL;
    if (!url) {
        showToast('当前没有可复制的远程访问地址', 'warning');
        return;
    }
    try {
        await copyToClipboard(url);
        showToast('远程访问地址已复制', 'success');
    } catch (e) {
        showApiError('复制失败: ', e);
    }
}


/** 构造最终 NO_PROXY：默认 localhost,127.0.0.1 + 用户输入（逗号分隔、去重）。 */
function composeNoProxy(extra) {
    const items = ['localhost', '127.0.0.1'];
    const seen = new Set(items.map(v => v.toLowerCase()));
    String(extra || '').split(',').forEach(raw => {
        const value = raw.trim();
        if (!value) return;
        const key = value.toLowerCase();
        if (seen.has(key)) return;
        seen.add(key);
        items.push(value);
    });
    return items.join(',');
}

/** 更新网络配置弹窗中的预览文本 */
export function updateProxyPreview() {
    const proxyEnabled = document.getElementById('proxyEnabled')?.checked;
    const proxyHost = document.getElementById('proxyHost')?.value.trim() || '127.0.0.1';
    const proxyPort = document.getElementById('proxyPort')?.value.trim() || '7897';
    const noProxy = composeNoProxy(document.getElementById('proxyNoProxy')?.value || '');
    const serviceHost = document.getElementById('serviceHost')?.value.trim() || '127.0.0.1';
    const servicePort = document.getElementById('servicePort')?.value.trim() || '49374';
    const preview = document.getElementById('proxyPreview');
    if (!preview) return;
    const parts = [];
    parts.push(`服务地址: ${serviceHost}:${servicePort}`);
    if (proxyEnabled) {
        const url = `http://${proxyHost}:${proxyPort}`;
        parts.push(`代理: HTTP_PROXY、HTTPS_PROXY、ALL_PROXY = ${url}；NO_PROXY = ${noProxy}`);
    } else {
        parts.push('代理未启用');
    }
    preview.textContent = parts.join('\n');
}


/** 将当前工作区网络配置加载到输入框（设置页「网络」分区）。 */
export async function loadProxyConfigToInputs() {
    const ws = activeWorkspaceId();
    let config;
    let loaded = true;
    try {
        config = await loadActiveNetworkConfig({ force: true });
    } catch (e) {
        loaded = false;
        config = null;
        showToast('获取当前工作区网络配置失败' + (ws !== 'local' ? '（远端节点可能未升级）' : '') + '：' + (e && e.message ? e.message : e), 'error');
    }
    if (activeWorkspaceId() !== ws) return;
    const serviceHostEl = document.getElementById('serviceHost');
    const servicePortEl = document.getElementById('servicePort');
    const proxyEnabledEl = document.getElementById('proxyEnabled');
    const proxyHostEl = document.getElementById('proxyHost');
    const proxyPortEl = document.getElementById('proxyPort');
    const proxyNoProxyEl = document.getElementById('proxyNoProxy');
    const servicePwdEl = document.getElementById('servicePassword');
    const actionsEl = document.getElementById('proxyModalActions');
    if (loaded && config) {
        serviceHostEl.value = config.serviceHost;
        servicePortEl.value = config.servicePort;
        if (servicePwdEl) servicePwdEl.value = config.servicePassword || '';
        proxyEnabledEl.checked = config.proxyEnabled;
        proxyHostEl.value = config.proxyHost;
        proxyPortEl.value = config.proxyPort;
        if (proxyNoProxyEl) proxyNoProxyEl.value = config.noProxy || '';
        renderUserEnvList(config.userEnv);
    } else {
        // 加载失败：清空表单，避免显示本机或上一工作区的旧参数造成误解（只读 + 禁用保存）
        serviceHostEl.value = '';
        servicePortEl.value = '';
        if (servicePwdEl) servicePwdEl.value = '';
        proxyEnabledEl.checked = false;
        proxyHostEl.value = '';
        proxyPortEl.value = '';
        if (proxyNoProxyEl) proxyNoProxyEl.value = '';
        renderUserEnvList([]);
    }
    // 只读状态跟随当前工作区的服务运行状态；配置获取失败时也禁止编辑，避免把回退/本机配置误存到当前节点
    const readonly = store.webRunning || !loaded;
    serviceHostEl.readOnly = readonly;
    servicePortEl.readOnly = readonly;
    // 口令是"启动服务时设置的密码"（启动时写入 service.json、由 opencode 进程读取），
    // 运行中修改不生效（需重启服务），因此服务运行期间与 host/port 一并置灰。
    if (servicePwdEl) servicePwdEl.readOnly = readonly;
    // 显示明文按钮（复用 provider 的 .btn-eye 交互）
    const pwdToggleEl = bindPasswordToggle('servicePassword', 'btnToggleServicePwd', { show: '显示口令', hide: '隐藏口令' });
    // 只读期间同步禁用"显示明文"按钮（与口令输入框状态保持一致）
    if (pwdToggleEl) pwdToggleEl.disabled = readonly;
    proxyEnabledEl.disabled = readonly;
    proxyHostEl.readOnly = readonly;
    proxyPortEl.readOnly = readonly;
    if (proxyNoProxyEl) proxyNoProxyEl.readOnly = readonly;
    // 只读（服务运行中）：整个操作区隐藏——保存不可用、也不再显示「关闭」按钮（点弹窗遮罩即可关闭）；
    // 编辑态显示「取消 + 保存」。
    if (actionsEl) actionsEl.style.display = readonly ? 'none' : '';
    if (readonly) {
        serviceHostEl.style.opacity = '0.6';
        servicePortEl.style.opacity = '0.6';
        if (servicePwdEl) servicePwdEl.style.opacity = '0.6';
        proxyHostEl.style.opacity = '0.6';
        proxyPortEl.style.opacity = '0.6';
        if (proxyNoProxyEl) proxyNoProxyEl.style.opacity = '0.6';
    } else {
        serviceHostEl.style.opacity = '';
        servicePortEl.style.opacity = '';
        if (servicePwdEl) servicePwdEl.style.opacity = '';
        proxyHostEl.style.opacity = '';
        proxyPortEl.style.opacity = '';
        if (proxyNoProxyEl) proxyNoProxyEl.style.opacity = '';
    }
    // 自定义环境变量只读态跟随服务运行状态（列表已在上面按加载结果回填或清空）
    applyUserEnvReadonly(readonly);
    if (loaded) {
        updateProxyPreview();
    } else {
        const preview = document.getElementById('proxyPreview');
        if (preview) preview.textContent = '无法获取当前工作区网络配置';
    }
}

/** 应用网络配置（保存到当前工作区节点的后端配置文件） */
export async function applyProxyConfig() {
    const serviceHost = document.getElementById('serviceHost').value.trim() || '127.0.0.1';
    const servicePort = document.getElementById('servicePort').value.trim() || '49374';
    const proxyEnabled = document.getElementById('proxyEnabled').checked;
    const proxyHost = document.getElementById('proxyHost').value.trim() || '127.0.0.1';
    const proxyPort = document.getElementById('proxyPort').value.trim() || '7897';
    const noProxy = document.getElementById('proxyNoProxy')?.value.trim() || '';
    // 服务访问口令（OpenCode v2 服务强制 Basic 认证）
    const pwdEl = document.getElementById('servicePassword');
    const servicePassword = pwdEl ? pwdEl.value.trim() : '';
    if (!/^\d{1,5}$/.test(servicePort)) {
        showToast('服务端口必须是数字', 'error');
        return;
    }
    if (proxyEnabled && !/^\d{1,5}$/.test(proxyPort)) {
        showToast('代理端口必须是数字', 'error');
        return;
    }
    // 自定义环境变量：任何一行非法 / 重名 / 使用保留键都会阻止保存
    const badRow = validateUserEnvDom();
    if (badRow) {
        const badKeyInput = badRow.querySelector('.mcp-kv-key');
        if (badKeyInput) badKeyInput.focus();
        showToast('请先修正自定义环境变量中的错误', 'error');
        return;
    }
    const userEnv = readUserEnvRows()
        .map(row => ({ key: String(row.key || '').trim(), value: row.value == null ? '' : String(row.value) }))
        .filter(row => row.key);
    try {
        await saveNetworkConfig({ serviceHost, servicePort, servicePassword, proxyEnabled, proxyHost, proxyPort, noProxy, userEnv });
    } catch (e) {
        showApiError('保存网络配置失败: ', e);
    }
}

// ============================
// 自定义环境变量（启动服务时注入 OpenCode 进程环境，走 cmd.Env，与便携 XDG 同一位置）
// ============================

/** 保留变量名：代理设置与便携 XDG 由后端注入，禁止在自定义区重复定义（比较时忽略大小写） */
const RESERVED_ENV_KEYS = [
    'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'NO_PROXY',
    'XDG_CONFIG_HOME', 'XDG_DATA_HOME', 'XDG_STATE_HOME', 'XDG_CACHE_HOME', 'XDG_RUNTIME_DIR',
];

/** 环境变量名合法格式（与后端 appendUserEnv 的校验保持一致） */
const ENV_KEY_RE = /^[A-Za-z_][A-Za-z0-9_]*$/;

/** 规范化自定义环境变量列表：只保留 {key, value} 两个字符串字段，key 去掉首尾空白 */
function normalizeUserEnvList(raw) {
    if (!Array.isArray(raw)) return [];
    return raw.filter(item => item && typeof item === 'object').map(item => ({
        key: String(item.key == null ? '' : item.key).trim(),
        value: String(item.value == null ? '' : item.value),
    }));
}

/** 校验单行自定义环境变量，返回错误文案；键值都空的行返回空串（保存时忽略） */
function validateUserEnvRow(row, rows, index) {
    const key = String(row.key || '').trim();
    const value = String(row.value == null ? '' : row.value);
    if (!key && !value) return '';
    if (!key) return '请填写变量名';
    if (!ENV_KEY_RE.test(key)) return '变量名只能包含字母、数字、下划线，且不能以数字开头';
    if (RESERVED_ENV_KEYS.indexOf(key.toUpperCase()) !== -1) {
        return key + ' 是保留变量（由代理设置/便携目录管理），请勿在此重复定义';
    }
    // 重名按大小写不敏感判断，避免 Windows 下大小写不同被视为两个变量
    for (let i = 0; i < rows.length; i++) {
        if (i === index) continue;
        if (String(rows[i].key || '').trim().toUpperCase() === key.toUpperCase()) {
            return '变量名重复：' + key;
        }
    }
    return '';
}

/** 从 DOM 行收集自定义环境变量（保留空键行，供保存校验“有值无键”使用） */
function readUserEnvRows() {
    const container = document.getElementById('userEnvList');
    if (!container) return [];
    return Array.from(container.querySelectorAll('.mcp-kv-row')).map(row => ({
        key: (row.querySelector('.mcp-kv-key')?.value) || '',
        value: (row.querySelector('.mcp-kv-value')?.value) || '',
    }));
}

/** 在行内显示 / 清除错误提示（KEY 输入框靠 .is-invalid 走 CSS 变量标红） */
function setUserEnvRowError(rowEl, message) {
    const keyInput = rowEl.querySelector('.mcp-kv-key');
    const errEl = rowEl.querySelector('.user-env-err');
    if (keyInput) keyInput.classList.toggle('is-invalid', !!message);
    if (errEl) errEl.textContent = message || '';
}

/** 重新校验整张列表并在每行显示错误，返回第一处错误的行元素（无错误返回 null） */
function validateUserEnvDom() {
    const container = document.getElementById('userEnvList');
    if (!container) return null;
    const rowEls = Array.from(container.querySelectorAll('.mcp-kv-row'));
    const rows = rowEls.map(rowEl => ({
        key: (rowEl.querySelector('.mcp-kv-key')?.value) || '',
        value: (rowEl.querySelector('.mcp-kv-value')?.value) || '',
    }));
    let firstBad = null;
    rowEls.forEach((rowEl, i) => {
        const message = validateUserEnvRow(rows[i], rows, i);
        setUserEnvRowError(rowEl, message);
        if (message && !firstBad) firstBad = rowEl;
    });
    return firstBad;
}

/** 追加一行自定义环境变量（key / value 可空），返回新建的行元素。
 *  DOM 结构对齐 MCP 配置的环境变量行：.mcp-kv-row > 两个 oc-input + oc-icon-button 删除按钮。 */
function appendUserEnvRow(key, value) {
    const container = document.getElementById('userEnvList');
    if (!container) return null;
    const row = document.createElement('div');
    row.className = 'mcp-kv-row';

    const keyInput = document.createElement('oc-input');
    keyInput.className = 'mcp-kv-key';
    keyInput.placeholder = 'KEY';
    keyInput.setAttribute('autocomplete', 'off');
    keyInput.value = key == null ? '' : String(key);

    const valueInput = document.createElement('oc-input');
    valueInput.className = 'mcp-kv-value';
    valueInput.placeholder = 'value';
    valueInput.setAttribute('autocomplete', 'off');
    valueInput.value = value == null ? '' : String(value);

    // 图标按钮统一为 <oc-icon-button>（与 MCP 的键值对行一致）
    const delBtn = document.createElement('oc-icon-button');
    delBtn.className = 'mcp-kv-del';
    delBtn.setAttribute('size', 'sm');
    delBtn.setAttribute('icon', 'i-x');
    delBtn.setAttribute('title', '删除这一行');
    delBtn.setAttribute('aria-label', '删除这一行');
    delBtn.addEventListener('click', function () {
        row.remove();
        // 删除后重校验剩余行（解除可能残留的“变量名重复”错误）
        validateUserEnvDom();
    });

    // 输入时清除本行错误（不实时报错，避免输入过程中被红线打扰）；保存时全量校验
    const clearRowError = function () { setUserEnvRowError(row, ''); };
    keyInput.addEventListener('input', clearRowError);
    valueInput.addEventListener('input', clearRowError);

    const errEl = document.createElement('div');
    errEl.className = 'user-env-err';

    row.appendChild(keyInput);
    row.appendChild(valueInput);
    row.appendChild(delBtn);
    row.appendChild(errEl);
    container.appendChild(row);
    return row;
}

/** 用列表重建自定义环境变量行（打开网络配置时调用） */
function renderUserEnvList(list) {
    const container = document.getElementById('userEnvList');
    if (!container) return;
    container.innerHTML = '';
    normalizeUserEnvList(list).forEach(item => appendUserEnvRow(item.key, item.value));
}

/** 点击「+ 添加环境变量」：追加空行并聚焦到变量名输入框 */
export function addUserEnvRow() {
    const row = appendUserEnvRow('', '');
    const keyInput = row && row.querySelector('.mcp-kv-key');
    if (keyInput) keyInput.focus();
}

/** 设置自定义环境变量区的只读态：服务运行中不可修改（与上方 host / port / 代理字段一致） */
function applyUserEnvReadonly(readonly) {
    const container = document.getElementById('userEnvList');
    if (container) {
        container.querySelectorAll('.mcp-kv-key, .mcp-kv-value').forEach(el => {
            el.readOnly = readonly;
            el.style.opacity = readonly ? '0.6' : '';
        });
        container.querySelectorAll('.mcp-kv-del').forEach(el => {
            el.disabled = readonly;
            el.style.opacity = readonly ? '0.4' : '';
        });
    }
    const addBtn = document.getElementById('btnAddUserEnv');
    if (addBtn) addBtn.disabled = readonly;
}

// ============================
// 页面 Web 服务 — frontend-web 启停 & 状态
// ============================

// 本机局域网 IPv4 缓存（软件启动时探测；用于监听地址默认值与二维码）
let lanIPv4Cache = null;

/** 探测并缓存本机局域网 IPv4（force=true 强制重新探测）。失败时缓存为空串。 */
export async function ensureLanIPv4(force) {
    if (!force && lanIPv4Cache !== null) return lanIPv4Cache;
    try {
        const ip = await api.GetLanIPv4();
        lanIPv4Cache = ip || '';
    } catch (e) {
        lanIPv4Cache = '';
    }
    return lanIPv4Cache;
}

// 状态查询请求序号：只允许最新一次查询写入 store，避免启动/自动启动期间旧响应覆盖新状态
let frontendWebStatusSeq = 0;

/** 检测页面 Web 服务是否正在运行 */
export async function checkFrontendWebStatus() {
    // Web 端不查询也不显示页面 Web 服务状态（配置只在桌面端可操作）
    if (!isDesktopRuntime()) return;
    const seq = ++frontendWebStatusSeq;
    try {
        const config = persistFrontendWebConfigFromInputs();
        const host = config.host || '0.0.0.0';
        const port = parseInt(config.port, 10) || 8081;
        const result = await api.GetFrontendWebStatus(host, port);
        if (seq !== frontendWebStatusSeq) return;
        store.frontendWebRunning = !!result.running;
        store.frontendWebURL = result.url || '';
    } catch (e) {
        if (seq !== frontendWebStatusSeq) return;
        store.frontendWebRunning = false;
        store.frontendWebURL = '';
    }
    renderFrontendWebStatus();
}

/** 运行中锁定监听地址/端口/访问密码输入框（避免运行中改动导致界面与后端不一致），停止后恢复可编辑 */
function syncFrontendWebInputsLocked() {
    ['frontendWebHost', 'frontendWebPort', 'frontendWebPassword'].forEach((id) => {
        const el = document.getElementById(id);
        if (el) el.disabled = !!store.frontendWebRunning;
    });
}

/** 渲染页面 Web 服务状态 UI */
export function renderFrontendWebStatus() {
    if (!isDesktopRuntime()) return;
    syncFrontendWebInputsLocked();
    const statusEl = document.getElementById('frontendWebStatus');
    const urlEl = document.getElementById('frontendWebUrl');
    const btnCopy = document.getElementById('btnCopyFrontendWebUrl');
    if (!statusEl || !urlEl || !btnCopy) return;
    statusEl.textContent = store.frontendWebRunning ? '运行中' : '未启动';
    statusEl.classList.toggle('frontend-web-status-running', store.frontendWebRunning);
    const accessUrl = store.frontendWebURL || '';
    urlEl.textContent = accessUrl || '--';
    urlEl.title = accessUrl || '';
    urlEl.href = accessUrl || '#';
    urlEl.classList.toggle('disabled', !accessUrl);
    btnCopy.disabled = !accessUrl;
    // 配置弹窗通过事件同步开关与「打开地址」可用态
    window.dispatchEvent(new CustomEvent('oc-frontend-web-status'));
    // 与状态同步刷新二维码（fire-and-forget，内部自行探测局域网地址）
    renderFrontendWebQr();
}

/** 判断监听地址是否为通配地址（0.0.0.0 / :: / 空），通配地址本机所有网卡均可访问 */
function isWildcardHost(host) {
    return !host || host === '0.0.0.0' || host === '::' || host === '[::]';
}

/** 判断监听地址是否只监听本机回环（127.0.0.1 / localhost / ::1） */
function isLoopbackHost(host) {
    return /^(127\.0\.0\.1|localhost|::1|\[::1\])$/i.test(host || '');
}

/** 计算二维码应指向的访问地址：
 *  - 监听地址是具体地址（局域网 IP / Tailscale IP / 主机名）时直接使用；
 *  - 监听 0.0.0.0 / :: / 本机回环 / 空时，用启动时探测的本机局域网 IP 替换（手机需要可访问地址）。
 *  端口为空时按 8081 处理；探测失败时返回空串（由调用方提示）。 */
async function resolveFrontendWebQrUrl(host, port) {
    const p = port || '8081';
    if (!isWildcardHost(host) && !isLoopbackHost(host)) {
        return 'http://' + host + ':' + p;
    }
    const lan = await ensureLanIPv4();
    return lan ? 'http://' + lan + ':' + p : '';
}

/** 渲染 Web 服务二维码（常驻）：
 *  - 未运行：直接用弹窗输入框的监听地址/端口生成预览二维码，提示「启动服务后生效」；
 *  - 运行中：用实际生效的访问地址；监听本机/通配地址时给黄色提示（建议改 0.0.0.0）。
 *  启动/停止服务后由 renderFrontendWebStatus 触发重新生成。 */
async function renderFrontendWebQr() {
    if (!isDesktopRuntime()) return;
    const box = document.getElementById('frontendWebQrBox');
    const hint = document.getElementById('frontendWebQrHint');
    if (!box || !hint) return;
    hint.classList.remove('warn');
    const running = !!(store.frontendWebRunning && store.frontendWebURL);
    let host = '', port = '';
    if (running) {
        // 运行中：以实际生效的访问地址为准
        try {
            const u = new URL(store.frontendWebURL);
            host = u.hostname; port = u.port;
        } catch (e) { /* 解析失败按不可用处理 */ }
    } else {
        // 未运行：用弹窗输入框当前值（弹窗未打开过时为空，将走"探测 IP + 默认端口"分支）
        host = (document.getElementById('frontendWebHost')?.value || '').trim();
        port = (document.getElementById('frontendWebPort')?.value || '').trim();
    }
    if (typeof QRCode === 'undefined') {
        box.innerHTML = '<div class="frontend-web-qr-empty">二维码库未加载</div>';
        return;
    }
    const qrUrl = await resolveFrontendWebQrUrl(host, port);
    if (!qrUrl) {
        box.innerHTML = '<div class="frontend-web-qr-empty">未能探测到局域网地址<br>请检查网络连接</div>';
        hint.textContent = running ? '手机扫码打开此页面' : '启动服务后生效';
        return;
    }
    if (!running) {
        hint.textContent = '启动服务后生效';
    } else if (isLoopbackHost(host)) {
        // 只监听本机回环：手机/其它设备无法访问，提示改为对外监听（0.0.0.0 本身是对外监听，不能报警）
        hint.textContent = '提示：服务仅监听本机（' + host + '），手机可能无法访问；建议将监听地址改为 0.0.0.0 后重启';
        hint.classList.add('warn');
    } else {
        hint.textContent = '手机扫码打开此页面';
    }
    // 幂等刷新：清空容器后重建实例（简单可靠，避免多实例叠加）
    box.innerHTML = '';
    new QRCode(box, { text: qrUrl, width: 176, height: 176, correctLevel: QRCode.CorrectLevel.M });
}

// ============================
// 远程访问 — OpenTunnel 隧道状态 & 操作
// ============================

let remoteStatusTimer = null;

/** 远程访问状态文案 */
function remoteStateText(state) {
    switch (state) {
        case 'provisioning': return '申请证书中';
        case 'connecting': return '连接中';
        case 'online': return '在线';
        case 'reconnecting': return '重连中';
        case 'error': return '出错';
        case 'stopped':
        default: return '未开启';
    }
}

/** 是否处于过渡状态（需要持续轮询刷新状态） */
function isRemoteTransitional() {
    return !!store.frontendRemoteRunning && (
        store.frontendRemoteState === 'provisioning' ||
        store.frontendRemoteState === 'connecting' ||
        store.frontendRemoteState === 'reconnecting'
    );
}

/** 渲染远程访问状态区块 */
function renderRemoteAccessStatus() {
    if (!isDesktopRuntime()) return;
    const sw = document.getElementById('cfgRemoteSwitch');
    const statusEl = document.getElementById('remoteAccessStatus');
    const progressEl = document.getElementById('remoteAccessProgress');
    const urlEl = document.getElementById('remoteAccessUrl');
    const descEl = document.getElementById('remoteAccessDesc');
    const hintEl = document.getElementById('remoteAccessHint');
    const resetBtn = document.getElementById('btnResetRemoteAccess');
    const copyBtn = document.getElementById('btnCopyRemoteAccessUrl');
    if (sw) sw.checked = !!store.frontendRemoteRunning;
    if (statusEl) {
        statusEl.textContent = remoteStateText(store.frontendRemoteState);
        statusEl.classList.toggle('remote-status-online', store.frontendRemoteState === 'online');
        statusEl.classList.toggle('remote-status-busy',
            store.frontendRemoteState === 'provisioning' ||
            store.frontendRemoteState === 'connecting' ||
            store.frontendRemoteState === 'reconnecting');
        statusEl.classList.toggle('remote-status-error', store.frontendRemoteState === 'error');
    }
    if (progressEl) {
        if (store.frontendRemoteState === 'provisioning') {
            progressEl.textContent = store.frontendRemoteProgress || '';
        } else if (store.frontendRemoteState === 'online' && store.frontendRemoteConnections > 0) {
            progressEl.textContent = '连接数 ' + store.frontendRemoteConnections;
        } else {
            progressEl.textContent = '';
        }
    }
    const showUrl = !!store.frontendRemoteURL &&
        (store.frontendRemoteState === 'online' ||
            store.frontendRemoteState === 'connecting' ||
            store.frontendRemoteState === 'reconnecting');
    if (urlEl) {
        urlEl.textContent = showUrl ? store.frontendRemoteURL : '--';
        urlEl.title = showUrl ? store.frontendRemoteURL : '';
        urlEl.href = showUrl ? store.frontendRemoteURL : '#';
        urlEl.classList.toggle('disabled', !showUrl);
    }
    if (copyBtn) copyBtn.disabled = !showUrl;
    if (descEl) {
        if (store.frontendRemoteState === 'error' && store.frontendRemoteError) {
            descEl.textContent = '错误：' + store.frontendRemoteError;
        } else if (store.frontendRemoteState === 'provisioning') {
            descEl.textContent = '正在申请隧道证书，首次开启可能需要几十秒…';
        } else if (store.frontendRemoteState === 'online') {
            descEl.textContent = '远程访问已开启：可通过上方隧道地址在外网访问';
        } else {
            descEl.textContent = '开启后显示可在外网访问的隧道地址';
        }
    }
    if (hintEl) {
        hintEl.textContent = (store.frontendRemoteState === 'online' && store.frontendRemoteExpiry)
            ? ('证书到期 ' + String(store.frontendRemoteExpiry).slice(0, 10))
            : '';
    }
    if (resetBtn) resetBtn.disabled = false;
}

/** 应用远程访问状态；若生效的访问地址变化则同步刷新主状态区与二维码 */
function applyRemoteAccessStatus(st) {
    if (!st) return;
    store.frontendRemoteRunning = !!st.running;
    store.frontendRemoteState = st.state || 'stopped';
    store.frontendRemoteURL = st.url || '';
    store.frontendRemoteError = st.error || '';
    store.frontendRemoteProgress = st.progress || '';
    store.frontendRemoteConnections = st.connections || 0;
    store.frontendRemoteExpiry = st.certificateExpiry || '';
    renderRemoteAccessStatus();
}

/** 按需安排轮询：申请证书/连接中/重连中每秒刷新一次，稳定后停止 */
function scheduleRemoteStatusPoll() {
    if (remoteStatusTimer) {
        clearTimeout(remoteStatusTimer);
        remoteStatusTimer = null;
    }
    if (isRemoteTransitional()) {
        remoteStatusTimer = setTimeout(() => { checkRemoteAccessStatus(); }, 1000);
    }
}

// 远程访问状态查询请求序号：只允许最新一次查询写入界面，避免旧响应覆盖启动后的状态
let remoteStatusSeq = 0;

/** 查询远程访问状态（桌面端使用；Web 端直接跳过） */
export async function checkRemoteAccessStatus() {
    if (!isDesktopRuntime()) return;
    if (remoteStatusTimer) {
        clearTimeout(remoteStatusTimer);
        remoteStatusTimer = null;
    }
    const seq = ++remoteStatusSeq;
    try {
        const st = await api.GetRemoteAccessStatus();
        if (seq !== remoteStatusSeq) return;
        applyRemoteAccessStatus(st);
    } catch (_) {
        if (seq !== remoteStatusSeq) return;
        /* 忽略调用失败，保留当前界面状态 */
    }
    scheduleRemoteStatusPoll();
}

/** 切换远程访问开关 */
export async function toggleRemoteAccess() {
    if (!isDesktopRuntime()) return;
    try {
        const st = store.frontendRemoteRunning
            ? await api.StopRemoteAccess()
            : await api.StartRemoteAccess();
        applyRemoteAccessStatus(st);
        if (st && st.error) {
            showToast('远程访问失败: ' + st.error, 'error');
        } else if (st && st.state === 'stopped') {
            showToast('远程访问已关闭', 'info');
        }
    } catch (e) {
        showApiError('远程访问操作失败: ', e);
    }
    scheduleRemoteStatusPoll();
}

/** 重置隧道（删除中继隧道与本地身份，下次开启重新申请） */
export async function resetRemoteAccess() {
    if (!isDesktopRuntime()) return;
    try {
        const st = await api.ResetRemoteAccess();
        applyRemoteAccessStatus(st);
        if (st && st.error) {
            showToast('重置隧道失败: ' + st.error, 'error');
        } else {
            showToast('隧道已重置', 'success');
        }
    } catch (e) {
        showApiError('重置隧道失败: ', e);
    }
    checkRemoteAccessStatus();
}

/** 启动页面 Web 服务 */
export async function startFrontendWeb() {
    if (!isDesktopRuntime()) return;
    const config = persistFrontendWebConfigFromInputs();
    const host = config.host;
    const portText = config.port;
    if (!/^\d{1,5}$/.test(portText)) {
        showToast('Web服务端口必须是数字', 'error');
        return;
    }
    const port = parseInt(portText, 10) || 8081;
    try {
        // 先把访问密码同步给后端（为空时后端会在启动时自动生成并随结果返回）
        await api.SetFrontendWebPassword(config.password || '');
        const result = await api.StartFrontendWeb(port, host);
        store.frontendWebRunning = !!result.running;
        store.frontendWebURL = result.url || '';
        // 首次启动自动生成的密码回填到输入框并保存，保证后续启动沿用同一密码
        if (result.password) {
            const passwordEl = document.getElementById('frontendWebPassword');
            if (passwordEl) passwordEl.value = result.password;
            persistFrontendWebConfigFromInputs();
        }
        // 状态刷新会同步重新生成二维码（使用实际生效的地址）
        renderFrontendWebStatus();
        if (store.frontendWebRunning) {
            showToast('Web服务已启动', 'success');
        } else if (result.error) {
            showToast('Web服务启动失败: ' + result.error, 'error');
        }
    } catch (e) {
        showApiError('Web服务启动失败: ', e);
    }
    checkFrontendWebStatus();
    checkRemoteAccessStatus();
}

/** 停止页面 Web 服务 */
export async function stopFrontendWeb() {
    if (!isDesktopRuntime()) return;
    try {
        await api.StopFrontendWeb();
        store.frontendWebRunning = false;
        store.frontendWebURL = '';
        renderFrontendWebStatus();
        showToast('Web服务已停止', 'info');
    } catch (e) {
        showApiError('Web服务停止失败: ', e);
    }
    checkFrontendWebStatus();
    checkRemoteAccessStatus();
}

/** 启停页面 Web 服务（供配置弹窗开关调用）。
 *  使用模块级在途 Promise 做互斥：连点/并发调用复用同一个任务，不重复启停。 */
let frontendWebToggling = null;
export function toggleFrontendWeb() {
    // Web 端不能启停页面 Web 服务
    if (!isDesktopRuntime()) return Promise.resolve();
    // 已有在途启停任务：复用同一个 Promise，避免重复启停；
    // 并发调用方（含自动启动）await 后会等到实际动作完成再读取 store 状态。
    if (frontendWebToggling) return frontendWebToggling;
    const task = (async () => {
        try {
            if (store.frontendWebRunning) {
                await stopFrontendWeb();
            } else {
                await startFrontendWeb();
            }
        } finally {
            frontendWebToggling = null;
            renderFrontendWebStatus();
        }
    })();
    frontendWebToggling = task;
    return task;
}

/** 保存「应用启动时自动启动」偏好（autoStartWeb / autoStartRemote），不影响当前运行状态。 */
export function setFrontendAutoStartPrefs(patch) {
    const cfg = getFrontendWebConfig();
    return saveFrontendWebConfig({
        host: cfg.host,
        port: cfg.port,
        password: cfg.password,
        autoStartWeb: patch && patch.autoStartWeb !== undefined ? !!patch.autoStartWeb : cfg.autoStartWeb,
        autoStartRemote: patch && patch.autoStartRemote !== undefined ? !!patch.autoStartRemote : cfg.autoStartRemote,
    });
}

/** 应用启动时按保存的偏好自动启动页面 Web 服务/远程访问（仅桌面端）。
 *  - autoStartWeb：按保存的 host/port/password 自动启动 Web 服务；
 *  - autoStartRemote：远程访问依赖 Web 服务，即使未勾选 autoStartWeb 也会先启动 Web 服务再开启远程访问。 */
export async function autoStartFrontendServices() {
    if (!isDesktopRuntime()) return;
    const cfg = getFrontendWebConfig();
    const wantWeb = !!(cfg.autoStartWeb || cfg.autoStartRemote);
    const wantRemote = !!cfg.autoStartRemote;
    if (!wantWeb) return;
    // 先刷新一次状态，避免与启动时其它状态检查并发把 store.frontendWebRunning 覆盖错
    await checkFrontendWebStatus();
    if (!store.frontendWebRunning) {
        // 复用 toggleFrontendWeb 的 busy 互斥，避免与用户手动点「启用 Web 服务」并发重复启动
        await toggleFrontendWeb();
    }
    if (wantRemote && store.frontendWebRunning) {
        // 先确认远程访问真实状态，避免页面重新加载时把已运行的远程访问误关掉
        await checkRemoteAccessStatus();
        if (!store.frontendRemoteRunning) {
            await toggleRemoteAccess();
        }
    }
}


// ============================
// 工作区切换 / 网络配置变更同步
// ============================
window.addEventListener('oc-workspace-switching', () => {
    // 工作区开始切换：丢弃旧工作区缓存；新工作区配置在 oc-workspace-changed 后重新加载
    activeNetworkConfigCache = null;
    activeNetworkConfigWorkspace = '';
    activeNetworkConfigLoading = null;
});
window.addEventListener('oc-workspace-changed', () => {
    const section = document.querySelector('.cfg-section[data-cfg-section="network"]');
    if (section && section.classList.contains('active')) {
        // 设置页网络分区正在显示：加载新工作区配置并回填输入框（内部会 force 刷新缓存）
        loadProxyConfigToInputs().catch(() => {});
    } else {
        loadActiveNetworkConfig().catch(() => {});
    }
});
// 当前节点网络配置变更（本机保存或其他客户端通过 WorkspaceCall 保存）：
// 强制刷新缓存（本机会同步 localStorage）；设置页网络分区正在显示且用户未在其中编辑时刷新输入框
window.addEventListener('oc-network-config-changed', (ev) => {
    const wid = ev && ev.detail && ev.detail.workspaceId;
    if (wid && wid !== activeWorkspaceId()) return;
    const section = document.querySelector('.cfg-section[data-cfg-section="network"]');
    const sectionActive = !!(section && section.classList.contains('active'));
    const editing = sectionActive && document.activeElement && section.contains(document.activeElement);
    if (sectionActive && !editing) {
        // 网络分区正在显示：loadProxyConfigToInputs 内部会 force 拉取并回填，避免再额外拉取一次
        loadProxyConfigToInputs().catch(() => {});
    } else {
        loadActiveNetworkConfig({ force: true }).catch(() => {});
    }
});
