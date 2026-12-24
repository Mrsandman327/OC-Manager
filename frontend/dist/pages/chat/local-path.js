// ============================================================
// chat/local-path.js — 正文里的本地路径 → 可点击
// ============================================================
// 匹配端只做一件事：认出路径并变成链接。
// 不判断文件类型、能不能预览、是不是目录——点击后全部交给内嵌文件浏览器。
// 统一走 openFileBrowserModal，桌面端和 Web 端行为一致，不使用独立窗口。
//
// 跨平台说明：
//  - Windows 绝对路径（E:\dir\a.png）、POSIX 绝对路径（/home/user/a.png）、
//    file:/// URI 都支持；
//  - 相对路径（doc/cover.png）：与官方 Web 端一致，先以当前项目目录为 location
//    调 GET /api/fs/find 搜索该相对路径（如 doc/cover.png → memory-mcp/doc/cover.png），
//    搜索失败/无结果再按项目目录直接拼接；
//  - 普通正文文本只链接化 Windows 盘符 / file:// 路径（避免误伤 /api/... 等站内路径）；
//    POSIX 绝对路径与相对路径只在「整段行内代码」里识别，并走保守规则。

import { api } from '../../core/apicall.js';
import { showToast } from '../../core/utils.js';
import { currentDir } from '../../core/state.js';
import { dirname, basename } from '../../core/path.js';
import { openFileBrowserModal } from '../filebrowser/browser.js';

// 优先匹配引号包裹的路径（允许空格），否则匹配裸路径（遇到空白/标点即结束）。
// 只认 Windows 盘符路径和 file:///，避免误伤普通网址与站点绝对路径。
const PATH_RE = /["']((?:file:\/\/\/?)?[A-Za-z]:[\\/][^"'\n]+)["']|(?<![A-Za-z0-9_:/])((?:file:\/\/\/?)?[A-Za-z]:[\\/][^\s<>"'|?*，。；：、！？）】]+)/g;

// 路径尾部常见的标点：链接化时剥掉，避免点开 404
const TRAILING_PUNCT = /[.,;:!?)\]}，。；：、！？）】]+$/;

/** 判断是否为绝对路径（Windows 盘符路径、反斜杠 UNC 网络路径、POSIX 根路径、file:// URI） */
export function isAbsoluteLocalPath(raw) {
    const p = String(raw || '');
    return /^[A-Za-z]:[\\/]/.test(p)
        || /^\\\\[^\\]/.test(p)   // \\host\share\... 反斜杠 UNC（排除裸 \\）
        || /^file:\/\//i.test(p)
        || p.startsWith('/');
}

/**
 * 判断整段行内代码是否像本地文件路径（用于相对路径与 POSIX 绝对路径）。
 * 规则刻意保守，避免把普通代码/网址误伤：
 *  - 不含空白；
 *  - 不是 URL scheme（http:、https:、data:、skill: 等）或以 // 开头；
 *  - 含目录分隔符 / 或 \；
 *  - 末尾有扩展名（纯文件名、a/b 这种片段不认，对应官方 Web 的 bare word 规则）。
 * @param {string} value 行内代码的纯文本
 * @returns {boolean}
 */
export function looksLikeFilePath(value) {
    const p = String(value || '').trim();
    if (!p || /\s/.test(p)) return false;
    if (/^[A-Za-z][A-Za-z0-9+.-]*:/.test(p)) return false;
    if (p.startsWith('//')) return false;
    if (!/[\\/]/.test(p)) return false;
    if (!/\.[A-Za-z0-9]{1,8}$/.test(p)) return false;
    return true;
}

/** 把一段文本里的绝对路径替换成可点击链接 */
function linkifyTextNode(node) {
    const text = node.nodeValue || '';
    if (!/[A-Za-z]:[\\/]/.test(text) && !/file:\/\//i.test(text)) return;

    const parts = [];
    let last = 0;
    let m;
    PATH_RE.lastIndex = 0;
    while ((m = PATH_RE.exec(text))) {
        const start = m.index;
        // m[1] 引号内路径（允许空格），m[2] 裸路径
        let raw = m[1] || m[2] || '';
        raw = raw.replace(TRAILING_PUNCT, '');
        // 以分隔符结尾说明路径还没写完（流式输出中），本轮先不链接化
        if (!raw || /[\\/]$/.test(raw) || raw.length < 4) continue;
        const end = start + raw.length;
        if (start > last) parts.push(document.createTextNode(text.slice(last, start)));
        const a = document.createElement('a');
        a.className = 'oc-local-path';
        a.dataset.path = raw;
        a.title = '在文件浏览器中打开';
        a.textContent = raw;
        parts.push(a);
        last = end;
        PATH_RE.lastIndex = end;
    }
    if (!parts.length) return;
    if (last < text.length) parts.push(document.createTextNode(text.slice(last)));
    const frag = document.createDocumentFragment();
    parts.forEach(function(p) { frag.appendChild(p); });
    node.parentNode.replaceChild(frag, node);
}

/**
 * 扫描容器内的普通文本节点，把本地绝对路径变成可点击链接；
 * 以及整段行内代码里的绝对/相对路径变成可点击链接。
 * 跳过代码块、已有链接，避免破坏 Markdown 结构。
 * @param {HTMLElement} container 已渲染正文的容器
 */
export function enhanceLocalPaths(container) {
    if (!container || typeof document.createTreeWalker !== 'function') return;
    if (container.dataset.localPathsDone === '1') return;
    container.dataset.localPathsDone = '1';

    // 模型经常把路径写成行内代码（反引号），渲染后是 <code>：
    // 语法高亮会把字符串染成蓝色，看起来像链接但点不了。
    // 这里只处理「整个行内代码内容就是一个路径」的情况，代码块（pre 内）不动。
    // 行内代码同时支持：Windows 绝对路径 / file:///（原逻辑）、
    // POSIX 绝对路径与相对路径（走 looksLikeFilePath 保守规则）。
    container.querySelectorAll('code').forEach(function(code) {
        if (code.closest('pre')) return;
        var value = (code.textContent || '').trim();
        if (!value || value.length < 4) return;
        // Windows 盘符路径 / file:// URI 直接认（目录也允许）；
        // 相对路径、POSIX 绝对路径必须满足 looksLikeFilePath（含扩展名等）
        var isWinAbsOrFileUri = /^(?:[A-Za-z]:[\\/]|file:\/\/)/i.test(value);
        if (!isWinAbsOrFileUri && !looksLikeFilePath(value)) return;
        var link = document.createElement('a');
        link.className = 'oc-local-path oc-local-path-code';
        link.dataset.path = value;
        link.title = '在文件浏览器中打开';
        link.textContent = value;
        code.replaceWith(link);
    });

    const walker = document.createTreeWalker(container, NodeFilter.SHOW_TEXT, {
        acceptNode: function(node) {
            const parent = node.parentElement;
            if (!parent) return NodeFilter.FILTER_REJECT;
            if (parent.closest('pre, code, a, textarea, script, style')) return NodeFilter.FILTER_REJECT;
            const value = node.nodeValue || '';
            return (/[A-Za-z]:[\\/]|file:\/\//i.test(value)) ? NodeFilter.FILTER_ACCEPT : NodeFilter.FILTER_REJECT;
        }
    });
    const nodes = [];
    while (walker.nextNode()) nodes.push(walker.currentNode);
    nodes.forEach(linkifyTextNode);
}

/**
 * 规范化本地路径：
 * - file:/// 地址去掉协议（Windows 的 file:///C:/... 还原为 C:/...，
 *   POSIX 的 file:///home/... 保留 /home/...）；
 * - Windows 盘符路径统一反斜杠；POSIX 路径统一正斜杠。
 * @param {string} raw 原始路径
 * @returns {string} 规范化后的路径
 */
function normalizeLocalPath(raw) {
    let p = String(raw || '').trim();
    if (/^file:\/\//i.test(p)) {
        p = p.replace(/^file:\/\/?/i, '');
        try { p = decodeURIComponent(p); } catch (_) { /* 保持原样 */ }
        if (/^\/[A-Za-z]:/.test(p)) p = p.slice(1);
    }
    if (/^[A-Za-z]:/.test(p)) {
        p = p.replace(/\//g, '\\');
    } else if (p.startsWith('/')) {
        p = p.replace(/\\/g, '/');
    }
    return p;
}

/** 折叠路径片段中的 . 与 ..（返回规范化后的段数组）。
 *  minDepth 为最少保留的段数（UNC 需保留 host/share 两段，越界的 .. 直接丢弃）。 */
function collapseSegments(s, minDepth) {
    const floor = minDepth || 0;
    const out = [];
    String(s || '').replace(/\\/g, '/').split('/').forEach(function(seg) {
        if (!seg || seg === '.') return;
        if (seg === '..') {
            if (out.length > floor) out.pop();
            return;
        }
        out.push(seg);
    });
    return out;
}

/** 折叠绝对路径中的 . 与 .. 段（E:\proj\docs\..\a.md → E:\proj\a.md），
 *  保留盘符 / UNC / POSIX 根前缀与原有分隔符风格；
 *  UNC 的 host/share 作为不可回退的根（与 Go filepath.Clean 语义一致）。 */
function collapsePathDots(full) {
    const raw = String(full || '');
    const drive = raw.match(/^[A-Za-z]:/);
    if (drive) return drive[0] + '\\' + collapseSegments(raw.slice(2)).join('\\');
    if (raw.startsWith('//')) return '//' + collapseSegments(raw.slice(2), 2).join('/');
    if (raw.startsWith('\\\\')) return '\\\\' + collapseSegments(raw.slice(2), 2).join('\\');
    if (raw.startsWith('/')) return '/' + collapseSegments(raw.slice(1)).join('/');
    return raw;
}

/**
 * 同步拼接相对路径（按当前项目目录直接拼，不做文件搜索）；本身是绝对路径时原样返回。
 * 仅作为兜底/测试使用；openLocalPath 对相对路径会先走 /api/fs/find 搜索。
 * 取不到会话目录时返回规范化后的原路径（由 openLocalPath 决定如何提示）。
 * @param {string} rawPath 绝对或相对路径
 * @returns {string} 解析后的绝对路径（无法解析时可能仍为相对路径）
 */
export function resolveLocalPath(rawPath) {
    let full = normalizeLocalPath(rawPath);
    if (isAbsoluteLocalPath(full)) return full;
    const base = currentDir();
    if (!base) return full;
    // Windows 基准目录（含盘符）用反斜杠拼，POSIX 基准目录用正斜杠拼
    const isWinBase = /^[A-Za-z]:/.test(base) || base.startsWith('\\\\');
    const sep = isWinBase ? '\\' : '/';
    const rel = isWinBase ? full.replace(/\//g, '\\') : full.replace(/\\/g, '/');
    full = normalizeLocalPath(base.replace(/[\\/]+$/, '') + sep + rel.replace(/^[\\/]+/, ''));
    return full;
}

/** 从 /api/fs/find 的候选里挑最匹配相对路径的结果。
 *  优先「完全相等或以 /rel 结尾」的路径（取最短），没有再回退到最短候选。 */
function pickBestFindMatch(paths, rel) {
    const norm = String(rel || '').replace(/\\/g, '/').replace(/^\.\//, '');
    if (!norm) return '';
    const suffix = '/' + norm;
    const exact = paths.filter(function(p) { return p === norm || p.endsWith(suffix); });
    if (exact.length) return exact.sort(function(a, b) { return a.length - b.length; })[0];
    return paths.slice().sort(function(a, b) { return a.length - b.length; })[0] || '';
}

/**
 * 解析相对路径（异步）：
 * - 传入 baseDir（显式基准目录，如文件预览里的被预览文档所在目录）时：
 *   直接在该目录下拼接（Markdown 相对链接应相对本文档目录，不走项目目录搜索）；
 * - 否则与官方 Web 一致，以项目目录为 location 调 /api/fs/find 搜索相对路径，
 *   得到相对项目根的命中路径（例如 doc/cover.png → memory-mcp/doc/cover.png）；
 *   搜索失败或无结果时回退到「项目目录 + 相对路径」（项目根下直接存在的情况）。
 * @param {string} rel 规范化后的相对路径
 * @param {string} [baseDir] 显式基准目录（绝对路径）
 * @returns {Promise<string>} 解析后的绝对路径（无法解析时仍返回相对路径）
 */
async function resolveRelativeLocalPath(rel, baseDir) {
    const explicitBase = String(baseDir || '').trim();
    if (explicitBase) {
        const isWinBase = /^[A-Za-z]:/.test(explicitBase) || explicitBase.startsWith('\\\\');
        const sep = isWinBase ? '\\' : '/';
        const relNorm = isWinBase ? rel.replace(/\//g, '\\') : rel.replace(/\\/g, '/');
        return normalizeLocalPath(explicitBase.replace(/[\\/]+$/, '') + sep + relNorm.replace(/^[\\/]+/, ''));
    }
    const base = currentDir();
    if (!base) return rel;
    const baseTrim = base.replace(/[\\/]+$/, '');
    try {
        const res = await api.OpenCodeCall(
            'GET',
            '/api/fs/find?query=' + encodeURIComponent(rel) + '&type=file&limit=200',
            null,
            base
        );
        const list = (res && Array.isArray(res.data)) ? res.data : [];
        const paths = list
            .map(function(item) { return (item && typeof item.path === 'string') ? item.path : ''; })
            .filter(Boolean);
        const best = pickBestFindMatch(paths, rel);
        if (best) {
            // 命中路径用 / 分隔（服务端返回相对项目根的路径）
            return normalizeLocalPath(baseTrim + '/' + best);
        }
    } catch (_) { /* 搜索失败：走直接拼接兜底 */ }
    const isWinBase = /^[A-Za-z]:/.test(base) || base.startsWith('\\\\');
    const sep = isWinBase ? '\\' : '/';
    const relNorm = isWinBase ? rel.replace(/\//g, '\\') : rel.replace(/\\/g, '/');
    return normalizeLocalPath(baseTrim + sep + relNorm.replace(/^[\\/]+/, ''));
}

/**
 * 打开正文里的本地路径（绝对路径或相对路径）：
 * 先确认文件存在，再交给文件浏览器定位预览；不存在再尝试当目录打开。
 * 目录/文件、能否预览、不可预览时的表现，都由文件浏览器决定。
 * @param {string} rawPath 绝对或相对路径
 * @param {string} [baseDir] 相对路径解析的显式基准目录（文件预览场景传被预览文档所在目录）
 */
export async function openLocalPath(rawPath, baseDir) {
    let full = normalizeLocalPath(rawPath);
    // 相对路径：有显式基准目录时按它拼接；否则与官方 Web 一致，先在项目目录内搜索，
    // 再把命中路径拼成绝对路径
    if (!isAbsoluteLocalPath(full)) {
        full = await resolveRelativeLocalPath(full, baseDir);
    }
    // 折叠 . 与 .. 段（如 E:\proj\docs\..\a.md → E:\proj\a.md）：
    // 避免把带 .. 的目录当 rootDir 传给文件浏览器（后端也会 Clean，但界面路径更规整）
    if (isAbsoluteLocalPath(full)) full = collapsePathDots(full);
    if (!isAbsoluteLocalPath(full)) {
        showToast('暂时只支持本地绝对路径或相对路径', 'warning');
        return;
    }
    // 根目录（Windows 盘符根 C:\、POSIX 根 /）直接打开该根
    if (full === '/' || /^[A-Za-z]:\\$/.test(full)) {
        openFileBrowserModal(full);
        return;
    }
    const rootDir = dirname(full);
    const name = basename(full);
    if (!rootDir || !name) {
        showToast('路径无效', 'warning');
        return;
    }

    // 先按文件处理：存在就打开所在目录并定位预览
    try {
        await api.StatBrowserFile(rootDir, '/' + name);
        openFileBrowserModal(rootDir, { initialPath: name });
        return;
    } catch (_) { /* 不是文件，继续尝试目录 */ }

    // 再按目录处理：能列出内容就打开目录
    try {
        await api.ListBrowserFiles(rootDir, '/' + name);
        openFileBrowserModal(full);
        return;
    } catch (_) {
        showToast('文件不存在或无法访问', 'warning');
    }
}


/**
 * 全局点击委托：命中 .oc-local-path（正文裸路径/行内代码路径，以及 sanitizeMarkedHtml
 * 转换出的 Markdown 本地链接）时，交给文件浏览器预览。主工作台（main.js）与独立文件
 * 浏览器窗口（filebrowser/entry.js）共用同一实现，避免两处规则不同步。
 * 链接上的 data-base 是相对路径的显式基准目录（文件预览的 Markdown 链接会带上）。
 * @param {MouseEvent} event 点击事件
 * @returns {boolean} 是否命中本地路径链接（命中时调用方应直接 return）
 */
export function tryHandleLocalPathClick(event) {
    const el = (event.target && event.target.closest)
        ? event.target.closest('.oc-local-path')
        : null;
    if (!el) return false;
    event.preventDefault();
    event.stopPropagation();
    const path = el.dataset.path || '';
    if (path) openLocalPath(path, el.dataset.base || '');
    return true;
}
