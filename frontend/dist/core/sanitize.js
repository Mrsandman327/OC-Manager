// ============================================================
// core/sanitize.js — Markdown / HTML 白名单清洗（公共实现）
// ============================================================
// 背景：聊天消息（chat/render.js）、文件预览（filebrowser/preview.js）、
// 知识库与项目配置视图都需要把 marked 渲染出的 HTML 再过滤一遍。
// 原实现有两套：聊天侧为黑名单（不清洗 href 协议，存在 javascript: 链接
// 穿透风险），预览侧为白名单（严格）。这里统一为白名单版：
//   - 只保留允许的标签，白名单外的标签降级为纯文本；
//   - 属性一律移除，仅放行 A[href]、IMG[src|alt]、DETAILS[open]；
//   - A[href]：http/https、mailto、# 锚点、/ 开头（站内/协议相对）保留 href 并补
//     target="_blank" + rel="noopener noreferrer"；指向本地路径（盘符绝对路径、file://、
//     相对路径）时不保留 href（防止 WebView 导航），改转成 .oc-local-path + data-path
//     （已剥掉 #锚点 / ?查询 并做百分号解码），点击由全局委托（main.js / 独立窗口
//     entry.js → local-path.js 的 tryHandleLocalPathClick）交给 openLocalPath 预览；
//     其余协议（javascript: / data: / tel: 等）删除 href。

/** 允许保留的标签集合（marked 常见输出 + 表格/图片/折叠块） */
const ALLOWED_TAGS = new Set(['A', 'P', 'BR', 'STRONG', 'EM', 'CODE', 'PRE', 'UL', 'OL', 'LI', 'BLOCKQUOTE', 'H1', 'H2', 'H3', 'H4', 'H5', 'H6', 'HR', 'TABLE', 'THEAD', 'TBODY', 'TR', 'TH', 'TD', 'IMG', 'DETAILS', 'SUMMARY']);

/** 规范化 Markdown 链接里的本地路径（markdown 会对空格/中文等做 URL 编码）：
 *  - 剥掉 #锚点 / ?查询（它们属于链接片段，不属于文件名）；
 *  - file:///E:/a → E:/a（去掉协议前缀并还原盘符）；
 *  - UNC file://host/share/a → //host/share/a（openLocalPath 把 / 开头的绝对路径直接交给文件浏览器）；
 *  - 去掉相对路径前导 ./；
 *  - 百分号解码（%20 → 空格、%E4%B8%AD → 中），编码非法时保留原样。
 *  返回空串表示没有有效路径。 */
function normalizeLocalHref(href) {
    var p = String(href || '').trim();
    if (/^file:\/\//i.test(p)) {
        // 先剥掉 #锚点 / ?查询：file://?x、file://#f 这类畸形写法不能把片段当成主机名
        var rest = p.split(/[?#]/)[0].replace(/^file:\/\//i, '');
        // file://localhost/... 表示本机：去掉 localhost 后按本地路径处理
        if (/^localhost(?:\/|$)/i.test(rest)) rest = rest.replace(/^localhost/i, '');
        if (!rest) return '';
        if (rest.charAt(0) !== '/') {
            if (/^[A-Za-z]:\//.test(rest)) {
                // file://C:/a：盘符被当成 host 的写法，按本地盘符路径处理
                p = rest;
            } else {
                // 真正的 UNC 网络路径：file://host/share/a -> //host/share/a
                p = '//' + rest;
            }
        } else {
            // file:///E:/a -> /E:/a -> E:/a；file:///home/a 保持 /home/a
            p = /^\/[A-Za-z]:/.test(rest) ? rest.slice(1) : rest;
        }
    }
    p = p.split(/[?#]/)[0].replace(/^\.\//, '');
    try { p = decodeURIComponent(p); } catch (_) { /* 保持原样 */ }
    return p;
}

/** 把 Markdown 链接里的本地路径转成可点击的本地路径链接：
 *  去掉 href（避免 WebView 导航/被外部链接拦截），挂 .oc-local-path + data-path，
 *  点击交给全局委托（local-path.js 的 tryHandleLocalPathClick）打开文件浏览器预览。
 *  调用时机在原始属性白名单循环之后，原 <a> 的 class/title 已被清掉，这里直接赋值即可。 */
function linkifyLocalHref(node, href) {
    node.removeAttribute('href');
    node.setAttribute('data-path', href);
    node.setAttribute('class', 'oc-local-path');
    node.setAttribute('title', '在文件浏览器中打开');
}

/** 清洗 marked 渲染结果：白名单标签 + 属性白名单 + href 协议校验 */
export function sanitizeMarkedHtml(html) {
    var template = document.createElement('template');
    template.innerHTML = html;
    sanitizeNodeTree(template.content, ALLOWED_TAGS);
    return template.innerHTML;
}

/** 递归清洗节点树：白名单外元素降级为其文本，属性按标签白名单放行 */
export function sanitizeNodeTree(root, allowedTags) {
    var children = Array.prototype.slice.call(root.childNodes || []);
    children.forEach(function(node) {
        if (node.nodeType === Node.TEXT_NODE) return;
        if (node.nodeType !== Node.ELEMENT_NODE) {
            root.removeChild(node);
            return;
        }
        if (!allowedTags.has(node.tagName)) {
            var text = document.createTextNode(node.textContent || '');
            root.replaceChild(text, node);
            return;
        }
        var attrs = Array.prototype.slice.call(node.attributes || []);
        // 外链的 target/rel 与本地路径链接都记下来，等原始属性白名单清理完再挂，
        // 避免原 <a> 自带的 class/title/target/rel 在后续循环里把新加的属性删掉
        var localPathHref = '';
        var blankTargetHref = false;
        attrs.forEach(function(attr) {
            var attrName = attr.name.toLowerCase();
            if (node.tagName === 'A' && attrName === 'href') {
                var href = (attr.value || '').trim();
                if (/^(https?:|mailto:|#|\/)/i.test(href)) {
                    blankTargetHref = true;
                } else if (/^file:\/\//i.test(href) || /^[A-Za-z]:[\\/]/.test(href)) {
                    // 本地绝对路径 / file: URL：转本地路径链接（由全局点击委托预览）
                    localPathHref = normalizeLocalHref(href);
                    if (!localPathHref) node.removeAttribute(attr.name);
                } else if (/^[A-Za-z][A-Za-z0-9+.-]*:/.test(href)) {
                    // 其他协议（javascript: / data: / tel: 等）：保持原行为，删除 href
                    node.removeAttribute(attr.name);
                } else {
                    // 相对路径：指向本地文件/目录（基准目录由点击时决定）
                    localPathHref = normalizeLocalHref(href);
                    if (!localPathHref) node.removeAttribute(attr.name);
                }
                return;
            }
            if (node.tagName === 'IMG' && (attrName === 'src' || attrName === 'alt')) {
                return;
            }
            if (node.tagName === 'DETAILS' && attrName === 'open') {
                return;
            }
            node.removeAttribute(attr.name);
        });
        if (blankTargetHref) {
            node.setAttribute('target', '_blank');
            node.setAttribute('rel', 'noopener noreferrer');
        }
        if (localPathHref) linkifyLocalHref(node, localPathHref);
        sanitizeNodeTree(node, allowedTags);
    });
}
