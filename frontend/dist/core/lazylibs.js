// ============================================================
// core/lazylibs.js — 大体积第三方 UMD 库按需加载
// ------------------------------------------------------------
// Office 预览（docx/excel/pptx）与 CodeMirror 合计约 4.8MB，之前全部在首屏同步加载，
// 通过中继远程访问时首屏很慢。改为真正用到时才注入 <script>，并保证重复调用只加载一次。
// ============================================================

const loadPromises = new Map();

/** 动态加载一次脚本（重复调用复用同一个 Promise；失败后可重试） */
export function loadScriptOnce(url) {
    if (loadPromises.has(url)) return loadPromises.get(url);
    const promise = new Promise((resolve, reject) => {
        const existing = document.querySelector('script[data-lazy-src="' + url + '"]');
        if (existing && existing.dataset.loaded === '1') {
            resolve();
            return;
        }
        const script = document.createElement('script');
        script.src = url;
        script.async = true;
        script.dataset.lazySrc = url;
        script.onload = () => {
            script.dataset.loaded = '1';
            resolve();
        };
        script.onerror = () => {
            loadPromises.delete(url);
            script.remove();
            reject(new Error('加载脚本失败: ' + url));
        };
        document.head.appendChild(script);
    });
    loadPromises.set(url, promise);
    return promise;
}

/** 加载脚本并确认全局对象已挂上；若脚本 onload 但全局对象缺失（文件异常/被拦截），
 *  清掉缓存和已加载的 script 标签，便于下次调用重新加载，而不是一直拿到空结果。 */
async function ensureGlobalScript(url, getGlobal) {
    const existing = getGlobal();
    if (existing) return existing;
    try {
        await loadScriptOnce(url);
    } catch (_) {
        return getGlobal();
    }
    if (getGlobal()) return getGlobal();
    loadPromises.delete(url);
    document.querySelectorAll('script[data-lazy-src="' + url + '"]').forEach((el) => el.remove());
    return getGlobal();
}

/** 确保 Office 预览库（docx 或 excel）已加载（window.jsPreviewDocx / window.jsPreviewExcel） */
export async function ensureOfficePreviewLib(kind) {
    if (kind === 'excel') {
        return ensureGlobalScript('/lib/js-preview-excel.umd.js', () => window.jsPreviewExcel);
    }
    return ensureGlobalScript('/lib/js-preview-docx.umd.js', () => window.jsPreviewDocx);
}

/** 确保 PPT 预览库已加载（window.pptxPreview） */
export async function ensurePptxPreviewLib() {
    return ensureGlobalScript('/lib/pptx-preview.umd.js', () => window.pptxPreview);
}

/** 确保 CodeMirror 代码编辑器已加载（window.ProjectConfigCodeEditor） */
export async function ensureCodeEditorLib() {
    return ensureGlobalScript('/lib/codemirror-project-config.js', () => window.ProjectConfigCodeEditor);
}

let backgroundPreloadStarted = false;

/** 首屏初始化完成后在浏览器空闲时后台预加载大体积库：
 *  - 先加载 CodeMirror（文件浏览器编辑 / diff 预览最常用），避免打开文件浏览器时现下卡住
 *  - 再依次加载 Office 预览库（docx → excel → pptx），每个之间稍作间隔，避免同时挤占隧道带宽
 *  - 失败静默；真正用到时 ensure* 会再次触发加载
 *  与按需加载共用 loadPromises，不会重复下载。 */
export function preloadHeavyLibsInBackground() {
    if (backgroundPreloadStarted) return;
    backgroundPreloadStarted = true;
    const wait = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
    const start = async () => {
        try {
            await ensureCodeEditorLib();
        } catch (_) { /* 失败静默，用时可重试 */ }
        await wait(800);
        try {
            await ensureOfficePreviewLib('docx');
        } catch (_) { /* 忽略 */ }
        await wait(800);
        try {
            await ensureOfficePreviewLib('excel');
        } catch (_) { /* 忽略 */ }
        await wait(800);
        try {
            await ensurePptxPreviewLib();
        } catch (_) { /* 忽略 */ }
    };
    if (typeof window.requestIdleCallback === 'function') {
        window.requestIdleCallback(() => { start(); }, { timeout: 3000 });
    } else {
        setTimeout(() => { start(); }, 800);
    }
}
