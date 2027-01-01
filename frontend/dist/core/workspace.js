// ============================================================
// OpenCode 管理中心 - 多工作区（本机 + 远端 OC）
// ============================================================
// 职责：
//   - 维护工作区列表与当前激活工作区（store.activeWorkspaceId / store.workspaceEpoch）
//   - 侧栏顶部的工作区切换器（含折叠态）与下拉菜单
//   - 工作区管理弹窗（添加/编辑/删除/登录远端 OC）与远端登录弹窗
//   - 切换工作区时重置本机运行时状态并按当前视图重新加载
// 远端节点的认证与转发由当前端 Go 后端完成，前端只通过统一入口 WorkspaceCall 调用。

import { store, ACTIVE_WORKSPACE_KEY } from './state.js';
import { api } from './apicall.js';
import { showToast, isDesktopRuntime, bindOverlayClose } from './utils.js';
import { clearClientUI } from '../pages/chat/service.js';
import { renderTabsBar, openSessionTab } from '../pages/chat/tabs.js';
import { resetSessionViewState, selectSession } from '../pages/chat/session.js';
import { loadActiveNetworkConfig } from '../pages/chat/config.js';
import { startEventStream } from '../pages/chat/events.js';
import { disposeTerminals } from '../pages/filebrowser/terminal.js';
import { isMobileTreeMode } from '../pages/chat/mobile.js';

// 上次激活的工作区 ID 存储在 localStorage（节点配置与密码由后端保存在本机配置文件）

let domReady = false;
let eventsBound = false;
let menuOpen = false;
// 节点状态推送版本号：refreshWorkspaces 拉取期间若收到状态推送，
// 合并响应时保留推送写入的较新状态字段，避免被列表响应的旧状态覆盖
let workspaceStatusSeq = 0;
let manageOverlayOpen = false;
let editingId = '';
// 每个工作区上次打开的多会话 Tab 与激活会话（仅内存缓存，切回时在会话树加载完成后校验恢复）
const workspaceTabsCache = new Map(); // workspaceId -> { openTabs: [{sessionID,title}], activeSessionId }
let pendingRestore = null;            // { workspaceId, openTabs, activeSessionId }

/** 切换走前保存当前工作区的打开 Tab 与激活会话 */
function saveWorkspaceTabs(wsId) {
    if (!wsId) return;
    // 正处于“等待恢复”且还没恢复出 Tab 就被切走：保留原缓存，避免用空列表覆盖
    if (pendingRestore && pendingRestore.workspaceId === wsId && !(store.openTabs && store.openTabs.length)) return;
    const tabs = (store.openTabs || [])
        .filter((t) => t && t.sessionID)
        .map((t) => ({ sessionID: t.sessionID, title: t.title || '' }));
    const active = store.activeTabId || store.currentSessionId || '';
    if (!tabs.length) {
        workspaceTabsCache.delete(wsId);
        return;
    }
    workspaceTabsCache.set(wsId, { openTabs: tabs, activeSessionId: active });
}

function clearWorkspaceTabs(wsId) {
    if (!wsId) return;
    workspaceTabsCache.delete(wsId);
    if (pendingRestore && pendingRestore.workspaceId === wsId) pendingRestore = null;
}

// 会话树加载完成：按 sessionMap 校验缓存的 Tab，过滤已删除会话后恢复 Tab 条并打开激活会话
window.addEventListener('oc-tree-built', (ev) => {
    const detail = (ev && ev.detail) || {};
    if (!pendingRestore) return;
    if (detail.epoch !== (store.workspaceEpoch || 0)) return;
    const workspaceId = pendingRestore.workspaceId;
    if ((store.activeWorkspaceId || 'local') !== workspaceId) return;
    // 树失败或暂时空树：保留 pendingRestore 与缓存，等后续树重建成功或下次切换再校验
    if (!detail.ok || detail.empty) return;
    const pending = pendingRestore;
    pendingRestore = null;
    // 等待期间用户已自行打开 Tab：以用户操作为准，放弃旧快照（不覆盖、不合并）
    if (store.openTabs && store.openTabs.length) {
        workspaceTabsCache.delete(workspaceId);
        return;
    }
    try {
        const sessionMap = store.sessionMap || {};
        const valid = pending.openTabs.filter((t) => t && t.sessionID && sessionMap[t.sessionID]);
        if (!valid.length) {
            workspaceTabsCache.delete(workspaceId);
            return;
        }
        const activeId = pending.activeSessionId && valid.some((t) => t.sessionID === pending.activeSessionId)
            ? pending.activeSessionId
            : valid[0].sessionID;
        // 窄屏单会话模式只恢复激活会话，避免 openSessionTab 内部关闭其它 Tab 导致状态不一致
        const restoreTabs = isMobileTreeMode()
            ? valid.filter((t) => t.sessionID === activeId)
            : valid;
        store.openTabs = [];
        restoreTabs.forEach((t) => openSessionTab(
            t.sessionID,
            (sessionMap[t.sessionID] && sessionMap[t.sessionID].title) || t.title || t.sessionID,
            true
        ));
        store.activeTabId = activeId;
        renderTabsBar();
        workspaceTabsCache.delete(workspaceId);
        selectSession(activeId).catch((e) => { console.warn('[workspace] 恢复激活会话失败:', e); });
    } catch (e) {
        console.warn('[workspace] 恢复 Tab 失败:', e);
        // 回滚可能注册了一半的 Tab 状态并重绘 Tab 栏
        store.openTabs = [];
        store.activeTabId = '';
        store.currentSessionId = '';
        try { renderTabsBar(); } catch (_) {}
        workspaceTabsCache.delete(workspaceId);
    }
});

// 服务未运行/离线：丢弃当前工作区缓存的 Tab 恢复状态
window.addEventListener('oc-workspace-tabs-clear', (ev) => {
    const wsId = ev && ev.detail && ev.detail.workspaceId;
    if (wsId) clearWorkspaceTabs(wsId);
});
let loginTargetId = '';
let loginThenSwitch = false;
// 切换意图序号：每次用户发起切换/直接切换自增，用于丢弃已过期的离线重连结果
let switchIntent = 0;
// 提交中标记：防止回车/快速双击重复发起保存或登录
let savingWorkspace = false;
let loggingIn = false;
// 弹窗会话序号：每次打开弹窗递增，用于丢弃「请求在途期间用户已关闭/重新打开弹窗」的过期结果
let manageModalSeq = 0;
let loginModalSeq = 0;

/** HTML 转义（节点名称、地址来自用户输入） */
function esc(value) {
    return String(value == null ? '' : value).replace(/[&<>"']/g, (c) => ({
        '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;'
    }[c]));
}

/** 读取错误消息文本（兼容 Wails 拒绝值与 HTTP 错误） */
function errorText(err) {
    if (!err) return '';
    if (typeof err === 'string') return err;
    if (err.message) return String(err.message);
    if (err.error) return String(err.error);
    try { return JSON.stringify(err); } catch (_) { return String(err); }
}

/** 本机工作区的占位信息（工作区列表尚未从后端加载时使用） */
function localPlaceholder() {
    return { id: 'local', name: '本机工作区', type: 'local', status: 'online' };
}

/** 按 ID 查找工作区；找不到时返回本机占位 */
function findWorkspace(id) {
    const list = store.workspaces || [];
    return list.find((w) => w.id === id) || null;
}

function activeWorkspace() {
    return findWorkspace(store.activeWorkspaceId || 'local') || localPlaceholder();
}

/* 工作区图标（方案 C：线性图标 + 按工作区分配的柔和色相） */
const WORKSPACE_ICONS = {
    local: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="3" y="4.5" width="18" height="13" rx="3"/><path d="M8 21h8M12 17.5V21"/></svg>',
    remote: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="12" cy="12" r="8.5"/><path d="M3.5 12h17"/><path d="M12 3.5c2.4 2.3 3.6 5.1 3.6 8.5s-1.2 6.2-3.6 8.5"/><path d="M12 3.5C9.6 5.8 8.4 8.6 8.4 12s1.2 6.2 3.6 8.5"/></svg>',
};
const WORKSPACE_TONES = ['violet', 'teal', 'amber'];

/** 根据工作区生成稳定的色相：本机固定蓝色，远端按 ID 哈希到紫/青/琥珀 */
function workspaceTone(ws) {
    if (!ws || ws.type === 'local' || ws.id === 'local') return 'blue';
    const key = String(ws.id || ws.name || '');
    let hash = 0;
    for (let i = 0; i < key.length; i++) {
        hash = (hash * 31 + key.charCodeAt(i)) >>> 0;
    }
    return WORKSPACE_TONES[hash % WORKSPACE_TONES.length];
}

/** 生成工作区图标块 HTML（图标 + 右下角常驻状态点） */
function workspaceTileHtml(ws, baseClass) {
    const tone = workspaceTone(ws);
    const icon = (ws && ws.type === 'remote') ? WORKSPACE_ICONS.remote : WORKSPACE_ICONS.local;
    return `<span class="${baseClass} ws-tone-${tone}">${icon}<i class="ws-dot ws-tile-dot ${statusClass(ws && ws.status)}"></i></span>`;
}

/** 状态对应的圆点样式类 */
function statusClass(status) {
    if (status === 'online') return 'online';
    if (status === 'connecting' || status === 'unauthenticated') return 'pending';
    return 'offline';
}

/** 状态文案 */
function statusText(ws) {
    if (!ws) return '';
    if (ws.type === 'local') return '本地';
    if (ws.status === 'online') return ws.latencyMs ? ('在线 · ' + ws.latencyMs + 'ms') : '在线';
    if (ws.status === 'unauthenticated') return '需要登录';
    if (ws.status === 'connecting') return '连接中';
    return '离线';
}

function persistActive(id) {
    try { localStorage.setItem(ACTIVE_WORKSPACE_KEY, id); } catch (_) { /* 忽略存储失败 */ }
}

/* ============================================================
   侧栏切换器
   ============================================================ */
function renderSwitcher() {
    const ws = activeWorkspace();
    const avatar = document.getElementById('wsSwitchAvatar');
    if (avatar) {
        const tone = workspaceTone(ws);
        avatar.className = 'ws-avatar ws-tone-' + tone;
        const icon = ws.type === 'remote' ? WORKSPACE_ICONS.remote : WORKSPACE_ICONS.local;
        avatar.innerHTML = icon + `<i class="ws-dot ws-tile-dot ${statusClass(ws.status)}"></i>`;
    }
    const nameEl = document.getElementById('wsSwitchName');
    if (nameEl) nameEl.textContent = ws.name || '本机工作区';
    const statusEl = document.getElementById('wsSwitchStatusText');
    if (statusEl) statusEl.textContent = statusText(ws);
    const btn = document.getElementById('wsSwitchBtn');
    if (btn) {
        const typeLabel = ws.type === 'remote' ? '远端' : '本机';
        btn.title = '切换工作区 · 当前：' + (ws.name || '本机工作区') + '（' + typeLabel + ' · ' + statusText(ws) + '）';
    }
    renderWsMenu();
    renderManageList();
    // 远端工作区下「在终端打开」属于本机桌面操作：隐藏；浏览器运行时同样不提供该按钮
    const btnWtOpen = document.getElementById('btnWtOpen');
    if (btnWtOpen) {
        const hide = ws.type === 'remote' || !isDesktopRuntime();
        btnWtOpen.style.display = hide ? 'none' : '';
    }
}

/* ============================================================
   工作区下拉菜单
   ============================================================ */
function renderWsMenu() {
    const listEl = document.getElementById('wsMenuList');
    if (!listEl) return;
    const list = (store.workspaces && store.workspaces.length) ? store.workspaces : [localPlaceholder()];
    listEl.innerHTML = list.map((ws) => {
        const isActive = ws.id === (store.activeWorkspaceId || 'local');
        const badge = ws.type === 'remote' ? '<span class="ws-badge">远端</span>' : '<span class="ws-badge">本地</span>';
        return `<button class="ws-option${ws.type === 'remote' ? ' remote' : ''}" type="button" data-ws-id="${esc(ws.id)}">
            ${workspaceTileHtml(ws, 'ws-option-avatar')}
            <span class="ws-option-meta">
                <span class="ws-option-name">${esc(ws.name)} ${badge}</span>
                <span class="ws-option-sub">${esc(statusText(ws))}</span>
            </span>
            <span class="ws-option-check">${isActive ? '✓' : ''}</span>
        </button>`;
    }).join('');
}

function positionWsMenu() {
    const btn = document.getElementById('wsSwitchBtn');
    const menu = document.getElementById('wsMenu');
    if (!btn || !menu) return;
    const sidebar = document.getElementById('sidebar');
    const collapsed = !!(sidebar && sidebar.classList.contains('collapsed'));
    const rect = btn.getBoundingClientRect();
    const menuWidth = Math.min(284, window.innerWidth - 16);
    let left = collapsed ? rect.right + 8 : rect.left;
    left = Math.max(8, Math.min(left, window.innerWidth - menuWidth - 8));
    let top = collapsed ? rect.top : rect.bottom + 4;
    const menuHeight = menu.offsetHeight || 240;
    if (top + menuHeight > window.innerHeight - 8) {
        top = Math.max(8, window.innerHeight - menuHeight - 8);
    }
    menu.style.left = left + 'px';
    menu.style.top = top + 'px';
}

function openWsMenu() {
    ensureDom();
    bindEvents();
    const menu = document.getElementById('wsMenu');
    if (!menu) return;
    renderWsMenu();
    menu.classList.add('open');
    menuOpen = true;
    positionWsMenu();
    // 打开菜单时静默刷新一次工作区状态（登录/断线后状态会更及时）
    refreshWorkspaces();
}

function closeWsMenu() {
    const menu = document.getElementById('wsMenu');
    if (menu) menu.classList.remove('open');
    menuOpen = false;
}

/* ============================================================
   工作区管理弹窗
   ============================================================ */
function renderManageList() {
    const listEl = document.getElementById('wsManageList');
    if (!listEl) return;
    const list = (store.workspaces && store.workspaces.length) ? store.workspaces : [localPlaceholder()];
    listEl.innerHTML = list.map((ws) => {
        const isLocal = ws.type === 'local';
        let primaryAction = '';
        if (!isLocal) {
            if (ws.status === 'offline') {
                primaryAction = `<oc-button variant="secondary" size="xs" data-ws-reconnect="${esc(ws.id)}">重连</oc-button>`;
            } else {
                primaryAction = `<oc-button variant="secondary" size="xs" data-ws-login="${esc(ws.id)}">${ws.status === 'unauthenticated' ? '登录' : '重新登录'}</oc-button>`;
            }
        }
        const actions = isLocal
            ? '<span class="ws-chip">当前本机</span>'
            : `<span class="ws-node-actions">
                 ${primaryAction}
                 <oc-button variant="secondary" size="xs" data-ws-edit="${esc(ws.id)}">编辑</oc-button>
                 <oc-button variant="secondary" size="xs" data-ws-del="${esc(ws.id)}">删除</oc-button>
               </span>`;
        const addr = isLocal ? '本地进程' : (ws.url || '');
        return `<div class="ws-node-row">
            ${workspaceTileHtml(ws, 'ws-node-avatar')}
            <span class="ws-node-info">
                <span class="ws-node-name">${esc(ws.name)}${isLocal ? ' <span class="ws-chip">本地</span>' : ''}</span>
                <span class="ws-node-addr">${esc(addr)}${isLocal ? '' : ' · ' + esc(statusText(ws))}</span>
            </span>
            ${actions}
        </div>`;
    }).join('');
}

function setAddStatus(text, kind) {
    const el = document.getElementById('wsAddStatus');
    if (!el) return;
    el.textContent = text || '';
    el.className = 'ws-form-status' + (kind ? ' ' + kind : '');
}

function resetWorkspaceForm() {
    editingId = '';
    const title = document.getElementById('wsFormTitle');
    if (title) title.textContent = '添加外部 OC';
    const nameEl = document.getElementById('wsAddName');
    const urlEl = document.getElementById('wsAddUrl');
    const pwdEl = document.getElementById('wsAddPwd');
    if (nameEl) nameEl.value = '';
    if (urlEl) urlEl.value = '';
    if (pwdEl) {
        pwdEl.value = '';
        pwdEl.placeholder = '远端 OC 的页面访问密码';
    }
    resetPasswordVisibility('wsAddPwd', 'wsToggleAddPwd');
    const cancelBtn = document.getElementById('wsAddCancel');
    if (cancelBtn) cancelBtn.style.display = 'none';
    const saveBtn = document.getElementById('wsAddSave');
    if (saveBtn) saveBtn.textContent = '保存并连接';
    setAddStatus('');
}

function openManageModal() {
    ensureDom();
    bindEvents();
    manageModalSeq++;
    resetWorkspaceForm();
    renderManageList();
    const overlay = document.getElementById('wsManageOverlay');
    if (overlay) overlay.classList.add('open');
    manageOverlayOpen = true;
    refreshWorkspaces();
    setTimeout(() => {
        const nameEl = document.getElementById('wsAddName');
        if (nameEl) nameEl.focus();
    }, 30);
}

function startEditWorkspace(id) {
    const ws = findWorkspace(id);
    if (!ws || ws.type !== 'remote') return;
    editingId = id;
    const title = document.getElementById('wsFormTitle');
    if (title) title.textContent = '编辑外部 OC';
    const nameEl = document.getElementById('wsAddName');
    const urlEl = document.getElementById('wsAddUrl');
    const pwdEl = document.getElementById('wsAddPwd');
    if (nameEl) nameEl.value = ws.name || '';
    if (urlEl) urlEl.value = ws.url || '';
    if (pwdEl) {
        pwdEl.value = '';
        pwdEl.placeholder = '留空则沿用已保存的访问密码';
    }
    resetPasswordVisibility('wsAddPwd', 'wsToggleAddPwd');
    const cancelBtn = document.getElementById('wsAddCancel');
    if (cancelBtn) cancelBtn.style.display = '';
    const saveBtn = document.getElementById('wsAddSave');
    if (saveBtn) saveBtn.textContent = '保存修改';
    setAddStatus('');
    if (nameEl) nameEl.focus();
}

function readWorkspaceForm() {
    return {
        name: (document.getElementById('wsAddName')?.value || '').trim(),
        url: (document.getElementById('wsAddUrl')?.value || '').trim(),
        password: document.getElementById('wsAddPwd')?.value || '',
    };
}

async function testRemoteWorkspace() {
    const input = readWorkspaceForm();
    if (!input.url) {
        setAddStatus('请填写访问地址。', 'err');
        return;
    }
    if (!/^https?:\/\//i.test(input.url)) {
        setAddStatus('访问地址需要以 https:// 或 http:// 开头。', 'err');
        return;
    }
    if (!input.password) {
        setAddStatus('测试连接需要填写访问密码。', 'err');
        return;
    }
    setAddStatus('正在测试连接…', 'busy');
    try {
        const res = await api.TestRemoteWorkspace({ name: input.name || '远端 OC', url: input.url, password: input.password });
        if (res && res.ok) {
            setAddStatus('连接成功' + (res.latencyMs ? ' · ' + res.latencyMs + 'ms' : ''), 'ok');
        } else {
            setAddStatus((res && res.message) || '连接失败', 'err');
        }
    } catch (e) {
        setAddStatus(errorText(e) || '连接失败', 'err');
    }
}

async function saveRemoteWorkspace() {
    if (savingWorkspace) return;
    const input = readWorkspaceForm();
    const savingEdit = !!editingId;
    if (!input.name) {
        setAddStatus('请填写工作区名称。', 'err');
        return;
    }
    if (!input.url) {
        setAddStatus('请填写访问地址。', 'err');
        return;
    }
    if (!/^https?:\/\//i.test(input.url)) {
        setAddStatus('访问地址需要以 https:// 或 http:// 开头。', 'err');
        return;
    }
    if (!savingEdit && !input.password) {
        setAddStatus('请填写访问密码。', 'err');
        return;
    }
    savingWorkspace = true;
    const modalSeq = manageModalSeq;
    const saveBtn = document.getElementById('wsAddSave');
    const testBtn = document.getElementById('wsAddTest');
    const cancelBtn = document.getElementById('wsAddCancel');
    if (saveBtn) saveBtn.disabled = true;
    if (testBtn) testBtn.disabled = true;
    if (cancelBtn) cancelBtn.disabled = true;
    setAddStatus(savingEdit ? '正在保存…' : '正在连接远端 OC…', 'busy');
    try {
        const info = savingEdit
            ? await api.UpdateRemoteWorkspace(editingId, input)
            : await api.AddRemoteWorkspace(input);
        // 请求在途期间用户关闭（或重新打开）了管理弹窗：只刷新列表并提示，不关闭新弹窗/不强行切换
        const stillOpen = isModalSessionStillOpen('wsManageOverlay', modalSeq, manageModalSeq);
        if (stillOpen) closeOverlay('wsManageOverlay');
        await refreshWorkspaces();
        if (!savingEdit && info && info.id && stillOpen) {
            // 新增成功后直接切换到新工作区
            switchWorkspace(info.id, true);
        } else {
            showToast('已保存工作区', 'success');
            if (stillOpen && info && info.id && store.activeWorkspaceId === info.id) {
                reloadCurrentView();
            }
        }
    } catch (e) {
        const stillOpen = isModalSessionStillOpen('wsManageOverlay', modalSeq, manageModalSeq);
        if (stillOpen) setAddStatus(errorText(e) || '保存失败', 'err');
        else showToast(errorText(e) || '保存失败', 'error');
    } finally {
        savingWorkspace = false;
        if (saveBtn) saveBtn.disabled = false;
        if (testBtn) testBtn.disabled = false;
        if (cancelBtn) cancelBtn.disabled = false;
    }
}

async function reconnectWorkspace(id) {
    const ws = findWorkspace(id);
    if (!ws || ws.type === 'local') return;
    showToast('正在重连远端工作区…', 'info');
    try {
        await api.ReconnectRemoteWorkspace(id);
        await refreshWorkspaces();
        showToast('已重新连接「' + ws.name + '」', 'success');
    } catch (e) {
        await refreshWorkspaces();
        openLoginModal(id, false);
    }
}

async function deleteWorkspace(id) {
    const ws = findWorkspace(id);
    if (!ws || ws.type === 'local') return;
    if (!confirm('删除远端工作区「' + ws.name + '」？仅移除本机配置，不影响远端 OC。')) return;
    try {
        await api.RemoveRemoteWorkspace(id);
        if (store.activeWorkspaceId === id) {
            // 删除当前工作区：先移除即将失效的列表项，再复用 switchWorkspace 的切换/清理流程回到本机
            store.workspaces = (store.workspaces || []).filter((w) => w.id !== id);
            if (!store.workspaces.some((w) => w.id === 'local')) {
                store.workspaces.unshift(localPlaceholder());
            }
            switchWorkspace('local', true, true);
            // switchWorkspace 会先保存旧工作区 Tab 缓存，删除后再清掉该缓存
            clearWorkspaceTabs(id);
        } else {
            clearWorkspaceTabs(id);
            await refreshWorkspaces();
        }
        showToast('已删除远端工作区', 'success');
    } catch (e) {
        showToast('删除失败: ' + errorText(e), 'error');
    }
}

/* ============================================================
   远端登录弹窗（会话失效 / 未登录 / 切换需登录节点）
   ============================================================ */
function setLoginStatus(text, kind) {
    const el = document.getElementById('wsLoginStatus');
    if (!el) return;
    el.textContent = text || '';
    el.className = 'ws-form-status' + (kind ? ' ' + kind : '');
}

function openLoginModal(id, thenSwitch) {
    const ws = findWorkspace(id);
    if (!ws || ws.type !== 'remote') return;
    ensureDom();
    bindEvents();
    loginModalSeq++;
    loginTargetId = id;
    loginThenSwitch = !!thenSwitch;
    const title = document.getElementById('wsLoginTitle');
    if (title) title.textContent = (thenSwitch ? '登录并切换到「' : '登录「') + ws.name + '」';
    const desc = document.getElementById('wsLoginDesc');
    if (desc) desc.textContent = '输入远端 OC Manager 的页面访问密码（' + (ws.url || '远端地址') + '）。';
    const pwdEl = document.getElementById('wsLoginPwd');
    if (pwdEl) pwdEl.value = '';
    resetPasswordVisibility('wsLoginPwd', 'wsToggleLoginPwd');
    setLoginStatus('');
    const overlay = document.getElementById('wsLoginOverlay');
    if (overlay) overlay.classList.add('open');
    setTimeout(() => { if (pwdEl) pwdEl.focus(); }, 30);
}

async function connectRemoteLogin() {
    if (loggingIn) return;
    const pwdEl = document.getElementById('wsLoginPwd');
    const password = pwdEl ? pwdEl.value : '';
    if (!password) {
        setLoginStatus('请输入访问密码。', 'err');
        return;
    }
    loggingIn = true;
    const modalSeq = loginModalSeq;
    const loginBtn = document.getElementById('wsLoginConnect');
    if (loginBtn) loginBtn.disabled = true;
    setLoginStatus('正在连接远端 OC…', 'busy');
    const targetId = loginTargetId;
    const shouldSwitch = loginThenSwitch;
    try {
        await api.LoginRemoteWorkspace(targetId, password);
        // 请求在途期间用户关闭（或重新打开）了登录弹窗：不再自动切换工作区
        const stillOpen = isModalSessionStillOpen('wsLoginOverlay', modalSeq, loginModalSeq);
        if (stillOpen) closeOverlay('wsLoginOverlay');
        await refreshWorkspaces();
        if (shouldSwitch && stillOpen) {
            switchWorkspace(targetId, true);
        } else {
            showToast('已登录远端工作区', 'success');
        }
    } catch (e) {
        const stillOpen = isModalSessionStillOpen('wsLoginOverlay', modalSeq, loginModalSeq);
        if (stillOpen) setLoginStatus(errorText(e) || '连接失败', 'err');
        else showToast(errorText(e) || '连接失败', 'error');
    } finally {
        loggingIn = false;
        if (loginBtn) loginBtn.disabled = false;
    }
}

function closeOverlay(id) {
    const overlay = document.getElementById(id);
    if (overlay) overlay.classList.remove('open');
    if (id === 'wsManageOverlay') manageOverlayOpen = false;
}

/** 请求发起时的弹窗会话仍有效且对应弹窗仍处于打开状态（否则视为用户已关闭/重开弹窗） */
function isModalSessionStillOpen(overlayId, requestSeq, currentSeq) {
    return requestSeq === currentSeq && !!document.getElementById(overlayId)?.classList.contains('open');
}

/* ============================================================
   切换工作区
   ============================================================ */
/** 清空当前工作区相关的运行时状态（会话、消息、标签页、面板缓存等） */
function resetWorkspaceRuntimeState() {
    // 清理旧工作区可能还在运行的轮询/渲染定时器与待处理帧
    try { clearInterval(store.refreshTimer); } catch (_) {}
    try { clearTimeout(store.sessionRefreshTimer); } catch (_) {}
    try { if (store.subtaskExtractionFrame && window.cancelAnimationFrame) window.cancelAnimationFrame(store.subtaskExtractionFrame); } catch (_) {}
    Object.assign(store, {
        refreshTimer: null,
        sessionRefreshTimer: null,
        pluginBuiltin: null,
        subtaskExtractionFrame: 0,
        dirBrowserCurrentPath: '',
        webRunning: false,
        webURL: '',
        webPending: '',
        currentSessionId: '',
        sessions: [],
        sessionStatuses: {},
        sessionStatusMeta: {},
        sessionErrors: {},
        sessionRunAlert: {},
        pendingWorkDir: '',
        sessionMap: {},
        openTabs: [],
        activeTabId: '',
        tabCacheVersion: {},
        tabRenderedVersion: {},
        tabScrollPositions: {},
        tabStickBottom: {},
        tabExpandedParts: {},
        serverStatus: { url: '', health: '未知', version: '' },
        mcpStatus: null,
        pluginStatus: null,
        messageCache: {},
        pagingCursorOverride: {},
        pagingEpoch: {},
        lastMessageCount: 0,
        lastSourceMessageCount: 0,
        messageLoadSeq: (store.messageLoadSeq || 0) + 1,
        sessionLoadSeq: {},
        expandedParts: {},
        markdownCache: {},
        userScrolling: false,
        attachedFiles: [],
        questionCustomInput: '',
        agentList: [],
        modelList: [],
        selectedAgent: '',
        selectedModel: '',
        selectedVariant: '',
        agentModelSelectorsLoaded: false,
        agentModelSelectorsDir: '',
        agentModelSyncedSession: '',
        manualSelectionBySession: {},
        subtaskSummaries: [],
        subtaskExtractionPending: false,
        detailMessageCache: {},
        detailLoading: {},
        detailMessageLoadSeq: (store.detailMessageLoadSeq || 0) + 1,
        detailExpandedParts: {},
        availableModels: [],
        skillsLoaded: false,
    });
    window._lastProjectTree = [];
    // 切换工作区后需要在新工作区重新调用 StartOpenCodeEvents（后端事件桥按当前后端重建）
    try { startEventStream.backendStarted = false; } catch (_) {}
    try { clearClientUI(); } catch (_) { /* 界面清理失败不影响切换 */ }
    try { renderTabsBar(); } catch (_) { /* 同上 */ }
    // 复位会话视图状态：右下角目录地址、发送按钮、子任务/待办/定时任务面板等，
    // 避免切换工作区后残留上一个工作区的会话目录地址与点击打开行为
    try { resetSessionViewState(); } catch (_) {}
    try {
        const dirEl = document.getElementById('ocSideDirPath');
        if (dirEl) {
            dirEl.textContent = '--';
            dirEl.title = '';
            dirEl.dataset.dir = '';
        }
    } catch (_) {}
}

/** 重新加载当前激活视图（复用各视图原有的懒加载入口：点击当前导航项） */
function reloadCurrentView() {
    const activeNav = document.querySelector('.nav-item.active[data-view]');
    if (activeNav) {
        activeNav.click();
        return;
    }
    import('../pages/chat/service.js').then((mod) => mod.checkWebStatus()).catch(() => {});
}

/**
 * 切换到指定工作区。
 * skipStatusCheck 为 true 时不检查节点状态（刚登录/刚添加后直接切换用）。
 */
export function switchWorkspace(id, skipStatusCheck, silent) {
    const ws = findWorkspace(id);
    if (!ws) {
        showToast('工作区不存在，请刷新后重试', 'error');
        return;
    }
    // 任何切换意图都先作废旧的挂起重连结果（包括点击当前已激活项的场景）
    switchIntent++;
    closeWsMenu();
    if (id === (store.activeWorkspaceId || 'local')) return;
    if (!skipStatusCheck && ws.type === 'remote') {
        if (ws.status === 'unauthenticated' || ws.status === 'offline') {
            openLoginModal(id, true);
            return;
        }
        // 重连中（connecting）不允许进入：此时远端尚未连上，切进去只会得到全空界面
        if (ws.status === 'connecting') {
            if (!silent) showToast('远端工作区「' + ws.name + '」正在连接中，请稍后重试', 'info');
            return;
        }
    }
    // 保存旧工作区打开的 Tab 与激活会话（内存缓存，用于下次切回恢复）
    saveWorkspaceTabs(store.activeWorkspaceId || 'local');
    // 切换前释放旧工作区的内嵌终端：此时 activeWorkspaceId 仍指向旧工作区，
    // PtyDelete 会正确发往旧工作区，避免旧 PTY 残留或切到新工作区后误删新工作区终端
    try { disposeTerminals(); } catch (_) {}
    // 递增代数：使旧工作区在途请求的响应被丢弃，避免旧数据写入新工作区
    store.workspaceEpoch = (store.workspaceEpoch || 0) + 1;
    store.activeWorkspaceId = id;
    persistActive(id);
    window.dispatchEvent(new CustomEvent('oc-workspace-switching', { detail: { workspaceId: id } }));
    resetWorkspaceRuntimeState();
    renderSwitcher();
    // 目标工作区有缓存时只挂起恢复：等会话树加载后再校验、创建 Tab 与打开激活会话
    const cachedTabs = workspaceTabsCache.get(id);
    pendingRestore = cachedTabs && cachedTabs.openTabs && cachedTabs.openTabs.length
        ? { workspaceId: id, openTabs: cachedTabs.openTabs.map((t) => ({ sessionID: t.sessionID, title: t.title || '' })), activeSessionId: cachedTabs.activeSessionId || '' }
        : null;
    window.dispatchEvent(new CustomEvent('oc-workspace-changed', { detail: { workspaceId: id } }));
    reloadCurrentView();
    if (!silent) showToast('已切换到「' + ws.name + '」', 'success');
}

function requestSwitchWorkspace(id) {
    const ws = findWorkspace(id);
    if (!ws) return;
    // 任何一次菜单选择都使旧的挂起重连失效（包括再次点击当前激活项）
    switchIntent++;
    closeWsMenu();
    if (id === (store.activeWorkspaceId || 'local')) return;
    if (ws.type === 'remote' && ws.status === 'offline') {
        // 离线多是网络抖动/对端休眠：先用已保存密码重连，失败再要求重新输入密码。
        // 记录本次切换意图，重连完成后若用户已切换/发起新的切换则丢弃结果。
        const intent = switchIntent;
        (async () => {
            try {
                showToast('正在重连远端工作区…', 'info');
                await api.ReconnectRemoteWorkspace(id);
                if (intent !== switchIntent) return;
                await refreshWorkspaces();
                if (intent !== switchIntent) return;
                switchWorkspace(id, true);
            } catch (_) {
                if (intent !== switchIntent) return;
                await refreshWorkspaces();
                if (intent !== switchIntent) return;
                openLoginModal(id, true);
            }
        })();
        return;
    }
    switchWorkspace(id, false);
}

/* ============================================================
   工作区状态实时同步
   ============================================================ */
/** 处理后端推送的节点状态变化（WorkspaceInfo）：更新对应工作区并重绘相关界面。 */
function applyWorkspaceStatusEvent(info) {
    if (!info || !info.id) return;
    const ws = (store.workspaces || []).find((w) => w.id === info.id);
    if (!ws) return;
    workspaceStatusSeq++;
    const prevStatus = ws.status || '';
    let changed = false;
    if (info.status !== undefined && ws.status !== info.status) {
        ws.status = info.status;
        changed = true;
    }
    if (info.error !== undefined && (ws.error || '') !== (info.error || '')) {
        ws.error = info.error;
        changed = true;
    }
    if (info.latencyMs !== undefined && (ws.latencyMs || 0) !== (info.latencyMs || 0)) {
        ws.latencyMs = info.latencyMs;
        changed = true;
    }
    // 远端节点离线/未认证：丢弃该工作区的 Tab 恢复缓存（服务离线不保留旧 Tab）
    if (ws.type === 'remote' && (ws.status === 'offline' || ws.status === 'unauthenticated')) {
        clearWorkspaceTabs(ws.id);
    }
    if (!changed) return;
    // renderSwitcher 内部已重建切换器、下拉菜单与管理列表，这里只需在菜单打开时同步位置
    try { renderSwitcher(); } catch (_) {}
    if (menuOpen) {
        try { positionWsMenu(); } catch (_) {}
    }
    // 当前激活的远端工作区状态变化提示一次；重连循环的 offline↔connecting 不重复弹提示
    // 未认证按后端错误文案区分（密码错误/缺少密码/登录会话失效）
    if ((store.activeWorkspaceId || 'local') === ws.id && ws.type === 'remote') {
        if (prevStatus === 'online' && ws.status === 'offline') {
            showToast('工作区「' + ws.name + '」连接已断开，正在重连', 'warning');
        } else if (ws.status === 'unauthenticated' && prevStatus !== 'unauthenticated') {
            showToast('工作区「' + ws.name + '」' + (ws.error || '需要重新登录'), 'warning');
        }
    }
}

/* ============================================================
   工作区列表刷新
   ============================================================ */
/** 静默刷新工作区列表与状态（菜单打开、保存/删除/登录后调用） */
export async function refreshWorkspaces() {
    try {
        const seqAtStart = workspaceStatusSeq;
        const list = await api.ListWorkspaces();
        if (!Array.isArray(list)) return;
        if (workspaceStatusSeq !== seqAtStart) {
            // 拉取期间收到过状态推送：保留推送写入的状态字段，其余字段（名称/地址等）仍用最新列表
            const prevById = new Map((store.workspaces || []).map((w) => [w.id, w]));
            list.forEach((w) => {
                const prev = prevById.get(w.id);
                if (prev) {
                    w.status = prev.status;
                    w.error = prev.error;
                    w.latencyMs = prev.latencyMs;
                }
            });
        }
        store.workspaces = list;
        // 清理后端已删除工作区（未走本地 deleteWorkspace 路径）残留的 Tab 缓存
        Array.from(workspaceTabsCache.keys()).forEach((key) => {
            if (key !== 'local' && !list.some((w) => w.id === key)) clearWorkspaceTabs(key);
        });
        const active = store.activeWorkspaceId || 'local';
        if (!list.some((w) => w.id === active)) {
            // 当前工作区已被删除/不可用：确保列表有本机项后走与切换一致的清理与重载流程
            if (!list.some((w) => w.id === 'local')) {
                list.unshift(localPlaceholder());
                store.workspaces = list;
            }
            switchWorkspace('local', true);
            // switchWorkspace 会先保存旧工作区缓存；仅对真正的远端工作区补清一次
            // （本机列表暂缺 local 时不能清 local 的缓存/pending）
            if (active !== 'local') clearWorkspaceTabs(active);
            return;
        }
        renderSwitcher();
        if (menuOpen) positionWsMenu();
    } catch (_) {
        // 刷新失败时保留现有列表（例如后端重启中）
    }
}

/* ============================================================
   DOM 构建与事件绑定
   ============================================================ */
function ensureDom() {
    if (domReady) return;
    const sidebar = document.getElementById('sidebar');
    if (sidebar) {
        let host = document.getElementById('wsSwitcher');
        if (!host) {
            host = document.createElement('div');
            host.className = 'ws-switcher';
            host.id = 'wsSwitcher';
            sidebar.insertBefore(host, sidebar.firstChild);
        }
        host.innerHTML = `<button class="ws-switch-btn" id="wsSwitchBtn" type="button" title="切换工作区">
            <span class="ws-avatar" id="wsSwitchAvatar"></span>
            <span class="ws-switch-text">
                <span class="ws-switch-name" id="wsSwitchName">本机工作区</span>
                <span class="ws-switch-status"><span id="wsSwitchStatusText">本地</span></span>
            </span>
            <svg class="ws-switch-chevron" viewBox="0 0 24 24" aria-hidden="true"><path d="M5 8h14l-7 8z"/></svg>
        </button>`;
    }
    if (!document.getElementById('wsRoot')) {
        const root = document.createElement('div');
        root.id = 'wsRoot';
        root.innerHTML = `
            <div class="ws-menu" id="wsMenu" role="menu">
                <div class="ws-menu-head">切换工作区</div>
                <div class="ws-menu-list" id="wsMenuList"></div>
                <div class="ws-menu-sep"></div>
                <button class="ws-menu-manage" id="wsMenuManage" type="button">
                    <span class="ws-menu-manage-icon" aria-hidden="true">
                        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                            <path d="M4 6h10M18 6h2M4 12h2M10 12h10M4 18h7M15 18h5"/>
                            <circle cx="16" cy="6" r="2"/><circle cx="8" cy="12" r="2"/><circle cx="13" cy="18" r="2"/>
                        </svg>
                    </span>
                    <span>管理工作区</span>
                </button>
            </div>
            <div class="modal-overlay ws-overlay" id="wsManageOverlay">
                <div class="modal modal-card ws-manage-modal" role="dialog" aria-modal="true" aria-label="管理工作区">
                    <div class="modal-header">
                        <h3>管理工作区</h3>
                        <oc-button variant="ghost" icon-only icon-mask="close" class="modal-close-btn" data-ws-close="wsManageOverlay" title="关闭（Esc）" aria-label="关闭"></oc-button>
                    </div>
                    <div class="modal-body">
                        <p class="ws-modal-desc">添加外部 OC（需开启页面 Web 服务并提供访问密码）：可填写局域网地址、内网映射地址或远程访问地址；本机工作区已内置，不能把当前本机 Web 服务的本地访问地址或远程访问地址添加为工作区。</p>
                        <div class="ws-section-title">已有工作区</div>
                        <div id="wsManageList"></div>
                        <div class="ws-sep"></div>
                        <div class="ws-section-title" id="wsFormTitle">添加外部 OC</div>
                        <div class="ws-form">
                            <div class="field field--md">
                                <label for="wsAddName">名称</label>
                                <oc-input id="wsAddName" placeholder="例如：公司电脑"></oc-input>
                            </div>
                            <div class="field field--md">
                                <label for="wsAddUrl">访问地址</label>
                                <oc-input id="wsAddUrl" placeholder="https://... 或 http://192.168.1.x:8081"></oc-input>
                                <div class="ws-hint">支持局域网地址、内网映射地址或远程访问地址；不能填当前本机 Web 服务的本地访问地址和远程访问地址。</div>
                            </div>
                            <div class="field field--md">
                                <label for="wsAddPwd">访问密码</label>
                                <div class="cfg-password-row">
                                    <oc-input id="wsAddPwd" type="password" placeholder="远端 OC 的页面访问密码" autocomplete="off"></oc-input>
                                    <button class="cfg-eye-btn" type="button" id="wsToggleAddPwd" title="显示密码" aria-label="显示密码" aria-pressed="false"><svg class="eye-on" viewBox="0 0 24 24" aria-hidden="true"><path d="M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7S2 12 2 12Z"/><circle cx="12" cy="12" r="3"/></svg>
                                    <svg class="eye-off" viewBox="0 0 24 24" aria-hidden="true"><path d="M3 3l18 18"/><path d="M10.6 10.6a3 3 0 0 0 4.2 4.2"/><path d="M9.9 5.2A10.6 10.6 0 0 1 12 5c6.5 0 10 7 10 7a17 17 0 0 1-3 4"/><path d="M6.6 6.6C3.6 8.5 2 12 2 12s3.5 7 10 7c1.3 0 2.5-.3 3.6-.7"/></svg></button>
                                </div>
                            </div>
                            <div class="ws-form-status" id="wsAddStatus"></div>
                        </div>
                    </div>
                    <div class="modal-footer">
                        <oc-button variant="secondary" size="sm" id="wsAddCancel" style="display:none">取消编辑</oc-button>
                        <oc-button variant="secondary" size="sm" id="wsAddTest">测试连接</oc-button>
                        <oc-button variant="primary" size="sm" id="wsAddSave">保存并连接</oc-button>
                    </div>
                </div>
            </div>
            <div class="modal-overlay ws-overlay" id="wsLoginOverlay">
                <div class="modal modal-card ws-login-modal" role="dialog" aria-modal="true" aria-label="登录远端工作区">
                    <div class="modal-header">
                        <h3 id="wsLoginTitle">登录远端工作区</h3>
                        <oc-button variant="ghost" icon-only icon-mask="close" class="modal-close-btn" data-ws-close="wsLoginOverlay" title="关闭（Esc）" aria-label="关闭"></oc-button>
                    </div>
                    <div class="modal-body">
                        <p class="ws-modal-desc" id="wsLoginDesc">输入该远端 OC Manager 的页面访问密码。</p>
                        <div class="ws-form">
                            <div class="field field--md">
                                <label for="wsLoginPwd">访问密码</label>
                                <div class="cfg-password-row">
                                    <oc-input id="wsLoginPwd" type="password" placeholder="输入访问密码" autocomplete="off"></oc-input>
                                    <button class="cfg-eye-btn" type="button" id="wsToggleLoginPwd" title="显示密码" aria-label="显示密码" aria-pressed="false"><svg class="eye-on" viewBox="0 0 24 24" aria-hidden="true"><path d="M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7S2 12 2 12Z"/><circle cx="12" cy="12" r="3"/></svg>
                                    <svg class="eye-off" viewBox="0 0 24 24" aria-hidden="true"><path d="M3 3l18 18"/><path d="M10.6 10.6a3 3 0 0 0 4.2 4.2"/><path d="M9.9 5.2A10.6 10.6 0 0 1 12 5c6.5 0 10 7 10 7a17 17 0 0 1-3 4"/><path d="M6.6 6.6C3.6 8.5 2 12 2 12s3.5 7 10 7c1.3 0 2.5-.3 3.6-.7"/></svg></button>
                                </div>
                            </div>
                            <div class="ws-form-status" id="wsLoginStatus"></div>
                        </div>
                    </div>
                    <div class="modal-footer">
                        <oc-button variant="secondary" size="sm" data-ws-close="wsLoginOverlay">取消</oc-button>
                        <oc-button variant="primary" size="sm" id="wsLoginConnect">连接</oc-button>
                    </div>
                </div>
            </div>
`;
        document.body.appendChild(root);
    }
    domReady = true;
}

/** 绑定密码输入框的显示/隐藏按钮（复用配置弹窗的 .cfg-eye-btn 外观与交互） */
function bindPasswordVisibility(inputId, buttonId) {
    const inputEl = document.getElementById(inputId);
    const btn = document.getElementById(buttonId);
    if (!inputEl || !btn) return;
    btn.addEventListener('click', () => {
        const show = inputEl.type === 'password';
        inputEl.type = show ? 'text' : 'password';
        btn.classList.toggle('is-visible', show);
        btn.title = show ? '隐藏密码' : '显示密码';
        btn.setAttribute('aria-label', show ? '隐藏密码' : '显示密码');
        btn.setAttribute('aria-pressed', show ? 'true' : 'false');
    });
}

/** 重置密码输入框为隐藏状态（每次打开弹窗时回到密文） */
function resetPasswordVisibility(inputId, buttonId) {
    const inputEl = document.getElementById(inputId);
    const btn = document.getElementById(buttonId);
    if (inputEl) inputEl.type = 'password';
    if (btn) {
        btn.classList.remove('is-visible');
        btn.title = '显示密码';
        btn.setAttribute('aria-label', '显示密码');
        btn.setAttribute('aria-pressed', 'false');
    }
}

function bindEvents() {
    if (eventsBound) return;
    eventsBound = true;

    // 节点状态变化由后端实时推送（在线/连接中/离线/未认证）：更新列表并重绘切换器、菜单与管理弹窗
    window.addEventListener('oc-workspace-status-changed', (ev) => {
        applyWorkspaceStatusEvent(ev && ev.detail);
    });

    document.getElementById('wsSwitchBtn')?.addEventListener('click', (e) => {
        e.stopPropagation();
        if (menuOpen) closeWsMenu(); else openWsMenu();
    });

    document.getElementById('wsMenu')?.addEventListener('click', (e) => {
        const option = e.target.closest('.ws-option');
        if (option && option.dataset.wsId) {
            requestSwitchWorkspace(option.dataset.wsId);
            return;
        }
        if (e.target.closest('#wsMenuManage')) {
            closeWsMenu();
            openManageModal();
        }
    });

    // 点击遮罩关闭：复用 bindOverlayClose，要求 mousedown 与 mouseup 都发生在遮罩本身，
    // 避免在弹窗内按下、拖到外部松开时误关闭弹窗
    bindOverlayClose(document.getElementById('wsManageOverlay'), () => closeOverlay('wsManageOverlay'));
    bindOverlayClose(document.getElementById('wsLoginOverlay'), () => closeOverlay('wsLoginOverlay'));

    document.getElementById('wsRoot')?.addEventListener('click', (e) => {
        if (!(e.target instanceof Element)) return;
        const closer = e.target.closest('[data-ws-close]');
        if (closer) {
            closeOverlay(closer.dataset.wsClose);
            return;
        }
        const reconnectBtn = e.target.closest('[data-ws-reconnect]');
        if (reconnectBtn) { void reconnectWorkspace(reconnectBtn.dataset.wsReconnect); return; }
        const loginBtn = e.target.closest('[data-ws-login]');
        if (loginBtn) { openLoginModal(loginBtn.dataset.wsLogin, false); return; }
        const editBtn = e.target.closest('[data-ws-edit]');
        if (editBtn) { startEditWorkspace(editBtn.dataset.wsEdit); return; }
        const delBtn = e.target.closest('[data-ws-del]');
        if (delBtn) { void deleteWorkspace(delBtn.dataset.wsDel); return; }
    });

    // 关闭按钮/取消按钮（包含 oc-button 组件，直接绑定避免阴影 DOM 事件重定向问题）
    document.querySelectorAll('#wsRoot [data-ws-close]').forEach((el) => {
        el.addEventListener('click', (e) => {
            e.stopPropagation();
            const overlayId = el.getAttribute('data-ws-close');
            if (overlayId) closeOverlay(overlayId);
        });
    });

    document.getElementById('wsAddTest')?.addEventListener('click', () => { void testRemoteWorkspace(); });
    document.getElementById('wsAddSave')?.addEventListener('click', () => { void saveRemoteWorkspace(); });
    bindPasswordVisibility('wsAddPwd', 'wsToggleAddPwd');
    bindPasswordVisibility('wsLoginPwd', 'wsToggleLoginPwd');
    document.getElementById('wsAddCancel')?.addEventListener('click', () => resetWorkspaceForm());
    document.getElementById('wsLoginConnect')?.addEventListener('click', () => { void connectRemoteLogin(); });
    // oc-input 转发的 keydown 是 CustomEvent，按键信息在 detail.originalEvent 中
    const bindEnterKey = (inputId, handler) => {
        document.getElementById(inputId)?.addEventListener('keydown', (e) => {
            // oc-input 会把原生 keydown 再次转发为 CustomEvent；只处理转发事件，
            // 避免原生冒泡 + 转发事件各触发一次导致重复提交
            const original = e && e.detail && e.detail.originalEvent;
            if (!original || original.key !== 'Enter') return;
            if (typeof original.preventDefault === 'function') original.preventDefault();
            handler();
        });
    };
    bindEnterKey('wsLoginPwd', () => { void connectRemoteLogin(); });
    bindEnterKey('wsAddPwd', () => { void saveRemoteWorkspace(); });

    // 点击菜单/切换器之外区域关闭菜单
    document.addEventListener('click', (e) => {
        if (!menuOpen) return;
        if (e.target instanceof Element && (e.target.closest('#wsMenu') || e.target.closest('#wsSwitchBtn'))) return;
        closeWsMenu();
    });
    document.addEventListener('keydown', (e) => {
        if (e.key !== 'Escape') return;
        if (menuOpen) { closeWsMenu(); return; }
        if (document.getElementById('wsLoginOverlay')?.classList.contains('open')) { closeOverlay('wsLoginOverlay'); return; }
        if (manageOverlayOpen) closeOverlay('wsManageOverlay');
    });
    window.addEventListener('resize', () => { if (menuOpen) closeWsMenu(); });
}

/* ============================================================
   启动初始化
   ============================================================ */
/**
 * 初始化多工作区 UI：构建侧栏切换器与弹窗、恢复上次可用的工作区。
 * 恢复规则：上次保存的工作区存在且远端在线时恢复；否则回退本机工作区。
 * 在 main.js 的初始数据加载之前等待本函数完成，避免初始请求打到错误的节点。
 */
export async function initWorkspaceUI() {
    ensureDom();
    bindEvents();
    // 先按本机工作区渲染，等列表返回后再恢复上次可用的工作区
    store.activeWorkspaceId = 'local';
    renderSwitcher();
    let preferred = 'local';
    try { preferred = localStorage.getItem(ACTIVE_WORKSPACE_KEY) || 'local'; } catch (_) { /* 忽略 */ }
    try {
        let list = await api.ListWorkspaces();
        // 若上次保存在远端工作区而启动探测尚未结束（连接中/离线可能是初始状态），
        // 轮询等待状态稳定（最长约 1.2 秒），再决定是否恢复。
        if (Array.isArray(list)) {
            for (let waited = 0; waited < 1200; waited += 150) {
                const preferredWs = list.find((w) => w.id === preferred);
                if (!preferredWs || preferredWs.type !== 'remote' ||
                    (preferredWs.status !== 'connecting' && preferredWs.status !== 'offline')) {
                    break;
                }
                await new Promise((resolve) => setTimeout(resolve, 150));
                try {
                    const again = await api.ListWorkspaces();
                    if (Array.isArray(again)) list = again;
                } catch (_) { break; }
            }
            store.workspaces = list;
            let pick = preferred || 'local';
            const found = list.find((w) => w.id === pick);
            if (!found || (found.type === 'remote' && found.status !== 'online')) {
                pick = 'local';
            }
            store.activeWorkspaceId = pick;
            persistActive(pick);
            renderSwitcher();
        }
    } catch (e) {
        console.warn('[workspace] 加载工作区列表失败:', e);
    }
    // 本机工作区等待网络配置加载完成（首次会把旧 localStorage 迁移到后端），确保后续启动/状态检查读到一致配置；
    // 远端工作区不阻塞首屏：远端请求最长可达 120 秒，启动/更新已由远端后端读自身配置，设置页打开时会强制加载
    if ((store.activeWorkspaceId || 'local') === 'local') {
        try { await loadActiveNetworkConfig(); } catch (_) { /* 加载失败时保持本机回退，设置页会提示 */ }
    } else {
        loadActiveNetworkConfig().catch(() => {});
    }
}