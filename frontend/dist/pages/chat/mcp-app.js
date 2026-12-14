// ============================================================
// pages/chat/mcp-app.js
// MCP Apps 渲染：读取 ui:// 资源，放进沙箱 iframe，并按官方协议与 App 通信。
//
// 协议与 opencode 桌面端对齐（MCP Apps / SEP-1865）：
//   App → 宿主   ui/initialize                      App 主动请求初始化
//   宿主 → App   { protocolVersion, hostInfo, hostCapabilities, hostContext }
//   App → 宿主   ui/notifications/initialized       App 就绪
//   宿主 → App   ui/notifications/tool-input        推工具入参
//   宿主 → App   ui/notifications/tool-result       推工具结果
//   App → 宿主   tools/call      → POST /app/call
//   App → 宿主   resources/read  → POST /app/resource
//   App → 宿主   ui/open-link    → 系统浏览器打开
//   App → 宿主   ui/notifications/size-changed      上报内容高度
//   宿主 → App   ui/notifications/host-context-changed  主题变化
//   宿主 → App   ui/resource-teardown               关闭时
//
// 弹窗外壳统一走 components/modal，这里只提供尺寸与 iframe 容器样式。
// ============================================================

import { api } from '../../core/apicall.js';
import { showToast } from '../../core/utils.js';
import { getTheme } from '../../core/theme.js';
import { createModal, openModal, closeModal } from '../../components/modal/modal.js';

// 对齐 opencode 桌面端的协议版本
const PROTOCOL_VERSION = '2026-01-26';
// 宿主能承载的最大高度（与官方 containerDimensions 一致）
const MAX_HEIGHT = 640;
// 允许通过 ui/open-link 打开的协议
const OPEN_LINK_PROTOCOLS = ['http:', 'https:', 'mailto:'];
// CSP 域名白名单格式（与官方一致）
const CSP_DOMAIN_RE = /^(?:https?|wss?):\/\/(?:\*\.)?[a-z0-9-]+(?:\.[a-z0-9-]+)*(?::(?:\d+|\*))?(?:\/[\w\-./~%]*)?$/i;

/** 过滤掉不被 CSP 信任的域名。 */
function filterDomains(list) {
    return (Array.isArray(list) ? list : []).filter(function (d) {
        return typeof d === 'string' && CSP_DOMAIN_RE.test(d);
    });
}

/**
 * 生成 App 的内容安全策略。
 * 资源可以在 _meta.ui.csp 里声明允许的域名，未声明时按最严格处理。
 */
function buildCsp(csp) {
    const c = csp || {};
    const resource = filterDomains(c.resourceDomains).join(' ');
    const connect = filterDomains(c.connectDomains).join(' ');
    const frame = filterDomains(c.frameDomains).join(' ');
    const baseUri = filterDomains(c.baseUriDomains).join(' ');
    return [
        "default-src 'none'",
        ("script-src 'self' 'unsafe-inline' 'unsafe-eval' blob: data: " + resource).trim(),
        ("style-src 'self' 'unsafe-inline' blob: data: " + resource).trim(),
        ("img-src 'self' data: blob: https: http: " + resource).trim(),
        ("font-src 'self' data: blob: " + resource).trim(),
        ("media-src 'self' data: blob: " + resource).trim(),
        ("worker-src 'self' blob: " + resource).trim(),
        'connect-src ' + (connect || "'none'"),
        'frame-src ' + (frame || "'none'"),
        "object-src 'none'",
        "form-action 'none'",
        'base-uri ' + (baseUri || "'self'")
    ].join('; ');
}

/** 把 CSP 注入到 App 的 HTML 里（优先插进 <head>，没有就放最前面）。 */
function injectCsp(html, csp) {
    const meta = '<meta http-equiv="Content-Security-Policy" content="' + csp + '">';
    const headMatch = html.match(/<head[^>]*>/i);
    if (headMatch) {
        const at = headMatch.index + headMatch[0].length;
        return html.slice(0, at) + meta + html.slice(at);
    }
    return meta + html;
}

/** 当前宿主上下文：主题、语言、时区、显示模式。 */
function hostContext() {
    let timeZone = 'UTC';
    try {
        timeZone = Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC';
    } catch (e) { /* 取不到就用 UTC */ }
    return {
        theme: getTheme(),
        locale: (navigator && navigator.language) || 'en',
        timeZone: timeZone,
        displayMode: 'inline',
        availableDisplayModes: ['inline'],
        containerDimensions: { maxHeight: MAX_HEIGHT },
        platform: 'desktop'
    };
}

/** 当前已打开的 App 弹窗句柄；同一时间只保留一个。 */
let activeApp = null;

/**
 * 打开一个 MCP App 弹窗。
 * @param {object} opts
 * @param {string} opts.server     MCP server 名
 * @param {string} opts.uri        ui:// 资源 URI
 * @param {string} opts.sessionID  当前会话 ID
 * @param {string} [opts.directory] 项目目录（location[directory]）
 * @param {string} [opts.title]     弹窗标题
 * @param {object} [opts.input]     触发它的工具入参
 * @param {object} [opts.result]    触发它的工具结果 { content, structuredContent, _meta }
 * @returns {Promise<{el: HTMLElement, destroy: Function}>}
 */
export async function openMcpApp(opts) {
    const server = opts.server;
    const uri = opts.uri;
    const sessionID = opts.sessionID;
    const directory = opts.directory || '';
    const toolInput = opts.input || {};
    const toolResult = opts.result || null;

    // 同一时间只保留一个 App 弹窗
    closeMcpApp();

    // 1) 统一弹窗外壳
    const overlay = createModal({
        modalClass: 'mcp-app-modal',
        title: opts.title || (server + ' · App'),
        bodyClass: 'mcp-app-body'
    });
    const bodyEl = overlay.querySelector('.modal-body');
    const cardEl = overlay.querySelector('.modal');

    // 标题栏右侧加「最大化 / 还原」按钮，放在关闭按钮左侧，外观与关闭按钮保持一致
    const headerEl = overlay.querySelector('.modal-header');
    const closeBtn = overlay.querySelector('.modal-close-btn');
    // 与 modal 的关闭按钮同款：oc-button ghost + icon-only + 外部 slot 图标
    const maxBtn = document.createElement('oc-button');
    maxBtn.setAttribute('variant', 'ghost');
    maxBtn.setAttribute('icon-only', '');
    maxBtn.className = 'mcp-app-max-btn';
    maxBtn.setAttribute('title', '最大化');
    maxBtn.setAttribute('aria-label', '最大化');
    setMaxIcon(false);

    /**
     * 切换按钮图标：内联 SVG，尺寸与描边对齐关闭按钮
     * （关闭按钮是 14px 遮罩图标，视觉描边约 1.5px）。
     */
    function setMaxIcon(maximized) {
        maxBtn.innerHTML = maximized
            ? '<svg slot="icon" viewBox="0 0 14 14" fill="none" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">'
                + '<path d="M4.6 1h7.4a1 1 0 0 1 1 1v7.4"></path>'
                + '<rect x="1" y="4.6" width="8.4" height="8.4" rx="2.2"></rect></svg>'
            : '<svg slot="icon" viewBox="0 0 14 14" fill="none" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">'
                + '<rect x="1" y="1" width="12" height="12" rx="2.4"></rect></svg>';
    }

    if (headerEl) {
        const actions = document.createElement('div');
        actions.className = 'mcp-app-head-actions';
        headerEl.appendChild(actions);
        // 最大化在左、关闭在右
        actions.appendChild(maxBtn);
        if (closeBtn) actions.appendChild(closeBtn);
    }

    /** 切换最大化：95vw × 92vh，再点还原成原来的固定尺寸。 */
    maxBtn.addEventListener('click', function (e) {
        e.stopPropagation();
        if (!cardEl) return;
        const maximized = cardEl.classList.toggle('is-maximized');
        maxBtn.title = maximized ? '还原' : '最大化';
        maxBtn.setAttribute('aria-label', maxBtn.title);
        setMaxIcon(maximized);
    });

    let iframe = null;
    let destroyed = false;
    let contentHeight = 0;
    let cspText = '';
    const themeObserver = new MutationObserver(function () {
        notifyContextChanged();
    });

    function postToApp(msg) {
        if (!iframe || !iframe.contentWindow) return;
        iframe.contentWindow.postMessage(msg, '*');
    }

    /** 宿主 → App：主题/语言等上下文变化。 */
    function notifyContextChanged() {
        postToApp({
            jsonrpc: '2.0',
            method: 'ui/notifications/host-context-changed',
            params: { theme: getTheme() }
        });
    }

    // ---------- 宿主侧请求处理（App 主动发起） ----------

    async function handleRequest(method, params) {
        const p = params || {};

        if (method === 'ui/initialize') {
            return {
                protocolVersion: p.protocolVersion || PROTOCOL_VERSION,
                hostInfo: { name: 'oc-manager', version: '' },
                hostCapabilities: {
                    openLinks: {},
                    serverTools: {},
                    serverResources: {},
                    logging: {},
                    sandbox: { csp: cspText, permissions: {} }
                },
                hostContext: hostContext()
            };
        }

        if (method === 'ping') return {};

        if (method === 'tools/call') {
            if (!p.name) throw new RpcError(-32602, 'tools/call needs a tool name');
            return callAppTool(p.name, p.arguments || {});
        }

        if (method === 'resources/read') {
            if (!p.uri) throw new RpcError(-32602, 'resources/read needs a uri');
            const res = await readAppResource(p.uri);
            // 官方实现会剥掉 type 字段，只留 uri/mimeType/text/blob
            return {
                contents: (res && res.contents ? res.contents : []).map(function (c) {
                    const copy = {};
                    Object.keys(c || {}).forEach(function (k) {
                        if (k !== 'type') copy[k] = c[k];
                    });
                    return copy;
                })
            };
        }

        if (method === 'ui/open-link') {
            const raw = String(p.url || '');
            let parsed = null;
            try { parsed = new URL(raw); } catch (e) { parsed = null; }
            if (!parsed || OPEN_LINK_PROTOCOLS.indexOf(parsed.protocol) < 0) {
                throw new RpcError(-32602, 'Invalid URL');
            }
            openExternal(parsed.href);
            return {};
        }

        if (method === 'ui/request-display-mode') {
            return { mode: 'inline' };
        }

        if (method === 'ui/message' || method === 'ui/update-model-context') {
            throw new RpcError(-32000, 'oc-manager does not accept this from MCP Apps yet');
        }

        throw new RpcError(-32601, 'Method not found: ' + method);
    }

    /** 用系统浏览器打开外部链接。 */
    function openExternal(url) {
        try {
            Promise.resolve(api.OpenURL(url)).catch(function () {
                window.open(url, '_blank', 'noopener');
            });
        } catch (e) {
            try { window.open(url, '_blank', 'noopener'); } catch (e2) { /* 忽略 */ }
        }
    }

    // App → 宿主：请求与通知
    async function onAppMessage(event) {
        if (destroyed || !iframe || event.source !== iframe.contentWindow) return;
        const msg = event.data;
        if (!msg || typeof msg !== 'object' || msg.jsonrpc !== '2.0') return;

        // 通知（无 id）
        if (msg.id === undefined || msg.id === null) {
            if (msg.method === 'ui/notifications/initialized') {
                // App 就绪：把触发它的工具入参与结果推过去
                postToApp({
                    jsonrpc: '2.0',
                    method: 'ui/notifications/tool-input',
                    params: { arguments: toolInput }
                });
                if (toolResult) {
                    postToApp({
                        jsonrpc: '2.0',
                        method: 'ui/notifications/tool-result',
                        params: toolResult
                    });
                }
            } else if (msg.method === 'ui/notifications/size-changed') {
                const h = Number(msg.params && msg.params.height);
                if (isFinite(h) && h > 0) contentHeight = Math.min(Math.max(Math.ceil(h), 0), MAX_HEIGHT);
            }
            return;
        }

        // 请求（有 id）
        const id = msg.id;
        try {
            const result = await handleRequest(String(msg.method || ''), msg.params);
            postToApp({ jsonrpc: '2.0', id: id, result: result });
        } catch (err) {
            postToApp({
                jsonrpc: '2.0',
                id: id,
                error: {
                    code: err instanceof RpcError ? err.code : -32000,
                    message: String((err && err.message) || err)
                }
            });
        }
    }

    // 宿主 → App：读取资源内容
    async function readAppResource(targetUri) {
        const res = await api.OpenCodeCall(
            'POST',
            '/api/experimental/mcp/' + encodeURIComponent(server) + '/app/resource',
            { sessionID: sessionID, uri: targetUri || uri },
            directory
        );
        return res && res.data ? res.data : res;
    }

    // 宿主 → App：代调 MCP 工具（会走 opencode 的权限流程）
    async function callAppTool(name, args) {
        const res = await api.OpenCodeCall(
            'POST',
            '/api/experimental/mcp/' + encodeURIComponent(server) + '/app/call',
            { sessionID: sessionID, name: name, arguments: args || null },
            directory
        );
        return res && res.data ? res.data : res;
    }

    /** 销毁：解绑监听、通知 App、移除弹窗节点。 */
    function destroy() {
        if (destroyed) return;
        destroyed = true;
        window.removeEventListener('message', onAppMessage);
        themeObserver.disconnect();
        try {
            postToApp({
                jsonrpc: '2.0',
                method: 'ui/resource-teardown',
                params: { reason: 'unmounted' }
            });
        } catch (e) { /* 忽略 */ }
        if (overlay.parentNode) {
            if (overlay.style.display !== 'none') closeModal(overlay);
            overlay.remove();
        }
        if (activeApp === handle) activeApp = null;
    }

    const handle = { el: overlay, destroy: destroy };
    if (activeApp) {
        try { activeApp.destroy(); } catch (e) { /* 忽略 */ }
    }
    activeApp = handle;
    overlay.addEventListener('modal:close', destroy);

    try {
        // 2) 读取 ui:// 文档
        const resource = await readAppResource(uri);
        if (destroyed) return handle;

        const contents = (resource && resource.contents) || [];
        // 优先取 uri 匹配的那份，否则取第一份
        let content = null;
        for (let i = 0; i < contents.length; i++) {
            if (contents[i] && contents[i].uri === uri) { content = contents[i]; break; }
        }
        if (!content) content = contents[0];
        if (!content) throw new Error('App 资源为空');
        // 只接受 text/html（含 text/html;profile=mcp-app）
        if (content.mimeType && String(content.mimeType).indexOf('text/html') !== 0) {
            throw new Error('不支持的视图类型：' + content.mimeType);
        }
        const html = content.text || '';
        if (!html) throw new Error('App 资源为空');

        // 资源声明的安全策略
        const uiMeta = (content._meta && content._meta.ui) || {};
        cspText = buildCsp(uiMeta.csp);

        // 3) 沙箱 iframe
        iframe = document.createElement('iframe');
        iframe.className = 'mcp-app-frame';
        // 只给脚本与表单权限，不给 allow-same-origin：App 碰不到宿主 DOM 与存储
        iframe.setAttribute('sandbox', 'allow-scripts allow-forms');
        iframe.setAttribute('referrerpolicy', 'no-referrer');
        iframe.srcdoc = injectCsp(html, cspText);
        bodyEl.appendChild(iframe);

        window.addEventListener('message', onAppMessage);
        themeObserver.observe(document.documentElement, { attributes: true, attributeFilter: ['data-theme'] });

        // 4) 打开弹窗
        openModal(overlay);
    } catch (err) {
        destroy();
        showToast('打开 App 失败：' + String((err && err.message) || err), 'error');
        throw err;
    }
    return handle;
}

/** JSON-RPC 错误，带官方约定的错误码。 */
class RpcError extends Error {
    constructor(code, message) {
        super(message);
        this.code = code;
    }
}

/** 关闭当前 App 弹窗（没有打开时什么都不做）。 */
export function closeMcpApp() {
    if (activeApp) {
        try { activeApp.destroy(); } catch (e) { /* 忽略 */ }
        activeApp = null;
    }
}
