// ============================================================
// core/local-images.js — Markdown 卡片中的本地图片加载
// ============================================================
// 背景：marked 渲染出的 <img src="C:\...\a.png"> 在浏览器/WebView 里
// 不是合法 URL，会直接破图。这里在渲染后扫描本地路径，通过
// api.ReadBrowserRawBase64 读取原始字节，替换为 data:image/... URL。
//
// 支持：
//   - Windows 盘符路径：C:\dir\a.png / C:/dir/a.png
//   - POSIX 绝对路径：/home/user/a.png（常见本地根前缀）
//   - file:/// URI（Windows 与 POSIX 均可）
//   - UNC file URI：file://host/share/a.png（网络共享路径）
//   - 相对路径：images/a.png（相对当前会话目录 baseDir）
// 跳过：
//   - http(s):、data:、blob:、// 协议相对、/ 站点绝对路径
//   - 非图片扩展名（避免把任意文件读进 DOM）

import { api } from './apicall.js';
import { dirname, basename } from './path.js';

/** 只处理常见图片扩展名 */
const IMAGE_EXT = /\.(png|jpe?g|webp|gif|bmp|svg|avif)$/i;

/** data URL 缓存：同一路径重复渲染时避免反复读盘。最多保留 50 条。 */
const dataUrlCache = new Map();
const CACHE_LIMIT = 50;

// POSIX 常见本地根目录前缀：/ 开头只有落在这些前缀下才当作本地绝对路径，
// 其它 / 开头（如 /assets/a.png）仍按站点绝对路径跳过，避免把站内图片当本地文件读。
const POSIX_LOCAL_ROOT_RE = /^\/(?:home|root|tmp|var|opt|usr|mnt|media|etc|srv|Users|Volumes|private)(?:\/|$)/;

/** 判断 src 是否是需要本地读取的图片路径 */
function isLocalImageRef(src) {
    if (!src) return false;
    // 已有可渲染协议，交给浏览器
    if (/^(https?:|data:|blob:|mailto:|#)/i.test(src)) return false;
    if (src.startsWith('//')) return false;
    // Windows 盘符绝对路径
    if (/^[a-zA-Z]:[\\/]/.test(src)) return true;
    // file:// 协议
    if (/^file:\/\//i.test(src)) return true;
    // POSIX 本地绝对路径（/home/...、/tmp/... 等常见根）：Linux 下本地图片走这里
    if (POSIX_LOCAL_ROOT_RE.test(src)) return true;
    // 其余 / 开头的站点绝对路径（如 /assets/a.png）不当作本地文件
    if (src.startsWith('/')) return false;
    // 其余按相对路径处理
    return true;
}

/** 把本地路径拆成 filebrowser 需要的 rootDir + /relPath（relPath 固定 / 分隔，兼容 Windows 与 POSIX） */
function toPathParts(src, baseDir) {
    let p = src;
    if (/^file:\/\//i.test(p)) {
        p = p.replace(/^file:\/\/?/i, '');
        // UNC 网络路径：file://host/share/a.png → \\host\share\a.png
        // 去掉 file:// 后既不以 / 开头也不是盘符（file:///C:/...）时按 UNC 处理；
        // 不能落到下面的相对路径分支，否则会按 baseDir 拼出错误路径导致图片读取失败。
        if (!p.startsWith('/') && !/^[a-zA-Z]:/.test(p)) {
            try { p = decodeURIComponent(p); } catch (_) { /* 保持原样 */ }
            const win = '\\\\' + p.replace(/\//g, '\\');
            // 至少要有 host、share、文件名三段（\\host\share\file）；
            // 只有 \\host 或 \\host\share 时没有目标文件，返回 null
            const segs = win.slice(2).split('\\').filter(Boolean);
            if (segs.length < 3) return null;
            const idx = win.lastIndexOf('\\');
            return { rootDir: win.slice(0, idx), relPath: '/' + win.slice(idx + 1) };
        }
        try { p = decodeURIComponent(p); } catch (_) { /* 保持原样 */ }
        // file:///C:/... → /C:/... → C:/...（Windows 盘符前的 / 去掉；POSIX 的 /home 保留）
        if (/^\/[a-zA-Z]:/.test(p)) p = p.slice(1);
    }
    // Windows 盘符绝对路径（C:\dir\a.png / C:/dir/a.png）
    if (/^[a-zA-Z]:[\\/]/.test(p)) {
        const win = p.replace(/\//g, '\\');
        const idx = win.lastIndexOf('\\');
        if (idx <= 2) return null; // 只有盘符，没有文件名（保持旧行为：不读取盘符根下的文件）
        // 目录 / 文件名切分统一走 core/path.js，避免各处重复实现
        return { rootDir: dirname(win), relPath: '/' + basename(win) };
    }
    // POSIX 绝对路径（/home/user/a.png）
    if (p.startsWith('/')) {
        const posix = p.replace(/\\/g, '/');
        const idx = posix.lastIndexOf('/');
        if (idx <= 0) return null; // 只有根或一级路径，不当作本地文件读取
        return { rootDir: dirname(posix), relPath: '/' + basename(posix) };
    }
    if (!baseDir) return null;
    // 相对路径：按 baseDir 拼接；relPath 各段统一用 / 连接（后端 filepath.FromSlash 适配平台）
    const rel = p.replace(/^[\\/]+/, '').split(/[\\/]/).filter(Boolean).join('/');
    if (!rel) return null;
    return { rootDir: baseDir, relPath: '/' + rel };
}

function remember(src, dataUrl) {
    if (dataUrlCache.size >= CACHE_LIMIT) {
        // 简单的 FIFO 淘汰：删掉最早插入的一条
        const first = dataUrlCache.keys().next().value;
        if (first !== undefined) dataUrlCache.delete(first);
    }
    dataUrlCache.set(src, dataUrl);
}

/**
 * 把容器内所有本地图片替换为 data URL。
 * 异步执行，不阻塞渲染；读取失败时保留原 src（浏览器显示 alt/破图）。
 *
 * @param {HTMLElement} container 已写入 Markdown HTML 的容器
 * @param {string} baseDir 相对路径的基准目录（通常是当前会话目录）
 */
export async function hydrateLocalImages(container, baseDir) {
    if (!container || typeof container.querySelectorAll !== 'function') return;
    const imgs = Array.from(container.querySelectorAll('img[src]'));
    if (imgs.length === 0) return;

    await Promise.all(imgs.map(async (img) => {
        if (img.dataset.localImageResolved === '1') return;
        let src = (img.getAttribute('src') || '').trim();
        if (!src) return;
        // marked 可能对中文/空格做 URL 编码；file: URL 在生成时已逐段 encodeURIComponent，
        // 由 toPathParts 统一 decodeURIComponent 一次。这里若再 decodeURI，会被二次解码，
        // 导致文件名里字面 %XX 序列（如 a%20b.png 编码为 a%2520b.png）被解错，故 file: 跳过。
        if (!/^file:\/\//i.test(src)) {
            try { src = decodeURI(src); } catch (_) { /* 保持原样 */ }
        }
        if (!isLocalImageRef(src)) return;

        const clean = src.split(/[?#]/)[0];
        if (!IMAGE_EXT.test(clean)) return;

        img.dataset.localImageResolved = '1';

        const cached = dataUrlCache.get(src);
        if (cached) {
            img.setAttribute('src', cached);
            return;
        }

        const parts = toPathParts(src, baseDir);
        if (!parts || !parts.rootDir) return;

        try {
            const raw = await api.ReadBrowserRawBase64(parts.rootDir, parts.relPath);
            const mime = String((raw && raw.mime) || '');
            // 只接受图片 MIME，防止把文本/二进制塞进 img
            if (!/^image\//i.test(mime) || !raw.base64) return;
            const dataUrl = 'data:' + mime + ';base64,' + raw.base64;
            remember(src, dataUrl);
            img.setAttribute('src', dataUrl);
        } catch (_) {
            // 读取失败：保留原 src
        }
    }));
}
