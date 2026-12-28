// ============================================================
// core/webauth.js — 页面 Web 服务（浏览器/手机访问）登录门禁
// ------------------------------------------------------------
// 仅浏览器模式使用：桌面 Wails 模式由本机 WebView 提供页面，不走 HTTP 鉴权。
// 流程：
//   1. 应用入口（index.html 内联脚本）在加载业务模块前调用 ensureWebAuth()；
//   2. 已登录（/api/auth/status 返回 authenticated:true）直接放行；
//   3. 未登录时显示全屏登录遮罩，输入访问密码 → POST /api/auth/login 写入 HttpOnly Cookie，
//      成功后继续加载业务模块（首次登录）或刷新页面（会话过期后重新登录）；
//   4. apicall 收到 401 时派发 oc-web-unauthorized 事件，这里重新显示登录遮罩。
// ============================================================

let overlayEl = null;
let overlayBound = false;
let pendingResolve = null;    // 首次加载时等待登录结果的 Promise resolve
let reloadAfterLogin = false; // 会话过期后重新登录：成功后刷新整个页面，避免残留半初始化状态

/** 查询服务端登录状态；网络异常按未登录处理 */
async function checkAuthStatus() {
    try {
        const resp = await fetch('/api/auth/status', { cache: 'no-store' });
        if (!resp.ok) return false;
        const data = await resp.json();
        return !!(data && data.authenticated);
    } catch (e) {
        return false;
    }
}

/** 创建登录遮罩（只创建一次，后续只切换显示） */
function createOverlay() {
    if (overlayEl) return overlayEl;
    const el = document.createElement('div');
    el.className = 'oc-auth-overlay';
    el.style.display = 'none';
    el.innerHTML = ''
        + '<div class="oc-auth-card">'
        + '  <div class="oc-auth-brand">OC Manager</div>'
        + '  <div class="oc-auth-desc">请输入访问密码</div>'
        + '  <form class="oc-auth-form" autocomplete="off">'
        + '    <input class="oc-auth-input" type="password" placeholder="访问密码" autocomplete="current-password" aria-label="访问密码" />'
        + '    <div class="oc-auth-error" role="alert"></div>'
        + '    <button class="oc-auth-submit" type="submit">进入</button>'
        + '  </form>'
        + '</div>';
    document.body.appendChild(el);
    overlayEl = el;

    const form = el.querySelector('.oc-auth-form');
    const input = el.querySelector('.oc-auth-input');
    const errorEl = el.querySelector('.oc-auth-error');
    const submitBtn = el.querySelector('.oc-auth-submit');

    form.addEventListener('submit', async (e) => {
        e.preventDefault();
        const password = input.value;
        if (!password) {
            errorEl.textContent = '请输入访问密码';
            input.focus();
            return;
        }
        errorEl.textContent = '';
        submitBtn.disabled = true;
        try {
            const resp = await fetch('/api/auth/login', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ password }),
            });
            if (!resp.ok) {
                const data = await resp.json().catch(() => null);
                errorEl.textContent = (data && data.error) || '登录失败，请重试';
                input.select();
                return;
            }
            // 登录成功：隐藏遮罩，交给回调决定继续初始化还是刷新页面
            el.style.display = 'none';
            input.value = '';
            const resolve = pendingResolve;
            pendingResolve = null;
            if (reloadAfterLogin) {
                location.reload();
            } else if (resolve) {
                resolve(true);
            }
        } catch (err) {
            errorEl.textContent = '无法连接服务，请检查网络';
        } finally {
            submitBtn.disabled = false;
        }
    });

    return el;
}

/** 显示登录遮罩并聚焦密码输入框 */
function showOverlay() {
    const el = createOverlay();
    el.style.display = 'flex';
    // 等遮罩显示后再聚焦，避免某些浏览器对隐藏元素聚焦失败
    setTimeout(() => el.querySelector('.oc-auth-input')?.focus(), 0);
}

/** 监听会话过期事件（只绑定一次） */
function bindUnauthorized() {
    if (overlayBound) return;
    overlayBound = true;
    window.addEventListener('oc-web-unauthorized', () => {
        // 登录遮罩已经显示时不重复处理
        if (overlayEl && overlayEl.style.display === 'flex') return;
        reloadAfterLogin = true;
        showOverlay();
    });
}

/** 确保当前浏览器已登录：未登录显示登录界面并等待登录成功。
 *  @returns {Promise<boolean>} 已登录（或重新登录成功）返回 true */
export async function ensureWebAuth() {
    bindUnauthorized();
    if (await checkAuthStatus()) return true;
    return await new Promise((resolve) => {
        pendingResolve = resolve;
        showOverlay();
    });
}
