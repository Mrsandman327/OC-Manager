// ============================================================
// core/highlight.js — 轻量代码高亮（无第三方依赖）
// 支持 JS / TS 常见语法：注释、字符串、关键字、字面量、数字、函数调用。
// 输出已转义的 HTML，token 用 .tok-* 类名着色（样式见 tree.css）。
// ============================================================

// 顺序很重要：字符串放在注释之前，模板字符串里的 // 才不会被误判成注释。
const TOKEN_RE = /(`(?:\\.|[^`\\])*`|"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*')|(\/\/[^\n]*|\/\*[\s\S]*?\*\/)|\b(const|let|var|function|async|await|return|if|else|for|while|do|switch|case|break|continue|class|new|import|from|export|default|try|catch|finally|throw|typeof|instanceof|in|of|this|super|extends|yield|delete|void|static|get|set|interface|type|enum|implements|public|private|protected|readonly|declare|namespace|as|satisfies|keyof|infer|is)\b|\b(true|false|null|undefined|NaN|Infinity)\b|\b(0[xX][0-9a-fA-F]+|\d+(?:\.\d+)?(?:[eE][+-]?\d+)?)\b|([A-Za-z_$][\w$]*)(?=\s*\()/g;

function escapeHtmlText(s) {
    return String(s)
        .replace(/&/g, '&amp;')
        .replace(/</g, '&lt;')
        .replace(/>/g, '&gt;');
}

/** 把源码转成带 .tok-* 着色 span 的 HTML（已转义）。 */
export function highlightCode(source) {
    const code = String(source || '');
    let out = '';
    let last = 0;
    TOKEN_RE.lastIndex = 0;
    let m;
    while ((m = TOKEN_RE.exec(code)) !== null) {
        out += escapeHtmlText(code.slice(last, m.index));
        const text = escapeHtmlText(m[0]);
        if (m[1]) out += '<span class="tok-str">' + text + '</span>';
        else if (m[2]) out += '<span class="tok-com">' + text + '</span>';
        else if (m[3]) out += '<span class="tok-kw">' + text + '</span>';
        else if (m[4]) out += '<span class="tok-lit">' + text + '</span>';
        else if (m[5]) out += '<span class="tok-num">' + text + '</span>';
        else if (m[6]) out += '<span class="tok-fn">' + text + '</span>';
        else out += text;
        last = m.index + m[0].length;
        // 防御：零长度匹配时手动前进，避免死循环
        if (m[0].length === 0) TOKEN_RE.lastIndex++;
    }
    out += escapeHtmlText(code.slice(last));
    return out;
}
