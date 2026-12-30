// ============================================================
// OpenCode 管理中心 - 主题切换
// ============================================================
export const THEME_KEY = 'oc-manager-theme';
export const NETWORK_CONFIG_KEY = 'oc-manager-proxy-config';

// 系统当前是否偏好深色外观（不支持 matchMedia 的旧环境按浅色处理）
function systemPrefersDark() {
    return !!(window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches);
}

// 读取用户主动选择的主题；未保存或值无效时返回空字符串，表示「跟随系统」
export function getStoredTheme() {
    const saved = localStorage.getItem(THEME_KEY);
    return saved === 'light' || saved === 'dark' ? saved : '';
}

// 当前实际生效的主题（light / dark）：
// 优先使用用户主动保存的主题，未保存过时默认跟随系统外观
export function getTheme() {
    return getStoredTheme() || (systemPrefersDark() ? 'dark' : 'light');
}

// 应用主题到界面（不写 localStorage，供初始化与跟随系统实时切换使用）
export function applyTheme(theme) {
    const resolved = theme === 'dark' ? 'dark' : 'light';
    document.documentElement.setAttribute('data-theme', resolved);
    updateThemeIcon(resolved);
    if (typeof window.syncProjectConfigEditorTheme === 'function') {
        window.syncProjectConfigEditorTheme(resolved);
    }
    if (typeof window.syncFileBrowserEditorTheme === 'function') {
        window.syncFileBrowserEditorTheme(resolved);
    }
}

// 用户主动切换主题：保存偏好并立即应用（之后不再跟随系统，直到用户再次更改）
export function setTheme(theme) {
    const resolved = theme === 'dark' ? 'dark' : 'light';
    localStorage.setItem(THEME_KEY, resolved);
    applyTheme(resolved);
}

function updateThemeIcon(theme) {
    const btn = document.getElementById('btnTheme');
    if (btn) btn.innerHTML = theme === 'dark'
        ? '<svg class="i" aria-hidden="true"><use href="#i-moon"></use></svg>'
        : '<svg class="i" aria-hidden="true"><use href="#i-sun"></use></svg>';
}

// 跟随系统：用户未主动保存主题时，系统外观变化后实时切换主题
if (window.matchMedia) {
    const darkQuery = window.matchMedia('(prefers-color-scheme: dark)');
    const handleSystemThemeChange = () => {
        if (!getStoredTheme()) applyTheme(systemPrefersDark() ? 'dark' : 'light');
    };
    if (typeof darkQuery.addEventListener === 'function') {
        darkQuery.addEventListener('change', handleSystemThemeChange);
    } else if (typeof darkQuery.addListener === 'function') {
        // 兼容旧版 WebView / 浏览器
        darkQuery.addListener(handleSystemThemeChange);
    }
}

// 初始应用主题：不写入 localStorage，保持「未设置时跟随系统」的语义
applyTheme(getTheme());
