// ============================================================
// chat/local-path.js — 正文里的本地绝对路径 → 可点击
// ============================================================
// 匹配端只做一件事：认出绝对路径并变成链接。
// 不判断文件类型、能不能预览、是不是目录——点击后全部交给内嵌文件浏览器。
// 统一走 openFileBrowserModal，桌面端和 Web 端行为一致，不使用独立窗口。

import { api } from '../../core/apicall.js';
import { showToast } from '../../core/utils.js';
import { openFileBrowserModal } from '../filebrowser/browser.js';

// 优先匹配引号包裹的路径（允许空格），否则匹配裸路径（遇到空白/标点即结束）。
// 只认 Windows 盘符路径和 file:///，避免误伤普通网址与站点绝对路径。
const PATH_RE = /["']((?:file:\/\/\/?)?[A-Za-z]:[\\/][^"'\n]+)["']|(?<![A-Za-z0-9_:/])((?:file:\/\/\/?)?[A-Za-z]:[\\/][^\s<>"'|?*，。；：、！？）】]+)/g;

// 路径尾部常见的标点：链接化时剥掉，避免点开 404
const TRAILING_PUNCT = /[.,;:!?)\]}，。；：、！？）】]+$/;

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
 * 扫描容器内的普通文本节点，把本地绝对路径变成可点击链接。
 * 跳过代码块、行内代码、已有链接，避免破坏 Markdown 结构。
 * @param {HTMLElement} container 已渲染正文的容器
 */
export function enhanceLocalPaths(container) {
    if (!container || typeof document.createTreeWalker !== 'function') return;
    if (container.dataset.localPathsDone === '1') return;
    container.dataset.localPathsDone = '1';

    // 模型经常把路径写成行内代码（反引号），渲染后是 <code>：
    // 语法高亮会把字符串染成蓝色，看起来像链接但点不了。
    // 这里只处理「整个行内代码内容就是一个绝对路径」的情况，代码块（pre 内）不动。
    container.querySelectorAll('code').forEach(function(code) {
        if (code.closest('pre')) return;
        var value = (code.textContent || '').trim();
        if (!/^[A-Za-z]:[\\/]/.test(value) && !/^file:\/\//i.test(value)) return;
        if (value.length < 4) return;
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

/** 把 file:/// 或正斜杠路径规范成 Windows 反斜杠绝对路径 */
function normalizeLocalPath(raw) {
    let p = String(raw || '').trim();
    if (/^file:\/\//i.test(p)) {
        p = p.replace(/^file:\/\/\/?/i, '');
        try { p = decodeURIComponent(p); } catch (_) { /* 保持原样 */ }
        if (/^\/[A-Za-z]:/.test(p)) p = p.slice(1);
    }
    return p.replace(/\//g, '\\');
}

/**
 * 打开正文里的本地路径：
 * 先确认文件存在，再交给文件浏览器定位预览；不存在再尝试当目录打开。
 * 目录/文件、能否预览、不可预览时的表现，都由文件浏览器决定。
 */
export async function openLocalPath(rawPath) {
    const full = normalizeLocalPath(rawPath);
    if (!/^[A-Za-z]:\\/.test(full)) {
        showToast('暂时只支持本地绝对路径', 'warning');
        return;
    }
    const idx = full.lastIndexOf('\\');
    // 只有盘符（C:\）时直接打开该盘
    if (idx <= 2) {
        openFileBrowserModal(full);
        return;
    }
    const rootDir = full.slice(0, idx);
    const name = full.slice(idx + 1);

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
