// ============================================================
// core/escape.js — HTML 转义与安全文本
// 只依赖浏览器 DOM，不 import 任何项目模块：
// core 与 components 都从这里取，避免 utils ↔ components 的循环依赖。
// ============================================================

/** HTML 文本转义：& < > " ' 由 textContent → innerHTML 自动处理 */
export function escapeHtml(text) {
    if (text == null) return '';
    const div = document.createElement('div');
    div.textContent = String(text);
    return div.innerHTML;
}

/** HTML 属性值转义：在 escapeHtml 基础上补引号转义，用于 title="..." 等属性上下文 */
export function escapeAttr(text) {
    return escapeHtml(text).replace(/"/g, '&quot;').replace(/'/g, '&#39;');
}

/** 任意值转安全文本：null/undefined → 空串，字符串原样，其它 JSON 化 */
export function safeText(value) {
    if (value == null) return '';
    if (typeof value === 'string') return value;
    return JSON.stringify(value, null, 2);
}

/** 归一化换行：
 *  - 真实 CRLF / CR 统一成 LF；
 *  - 工具结果有时是未解析的 JSON 字符串，里面的字面量 \r\n、\n、\t 还原成真实字符，
 *    否则界面上会显示成一整行反斜杠。
 *  注意：只用于纯文本展示（工具输入/输出），不要用在源码字符串上，
 *  否则代码里的 '\n' 字面量会被改坏。 */
export function normalizeNewlines(text) {
    let s = String(text == null ? '' : text);
    s = s.replace(/\r\n/g, '\n').replace(/\r/g, '\n');
    s = s.replace(/\\r\\n/g, '\n').replace(/\\n/g, '\n').replace(/\\t/g, '\t');
    return s;
}
