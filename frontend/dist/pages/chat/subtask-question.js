// ============================================================
// chat/subtask-question.js — 子任务提问弹窗
// ============================================================
// 背景：opencode v2 中 question 工具由 form 协议承载（事件 form.created /
// form.replied / form.cancelled，回复走 /api/session/{sid}/form/{fid}/reply）。
// 当前会话的提问由会话区 question 工具卡片（render.js 的 renderQuestionTool）内联展示；
// 子任务（子会话）不在 openTabs，其消息 part 事件会被消息缓存策略过滤，卡片拿不到数据，
// 因此这里监听 form.created，用输入区上方的浮层弹窗（与权限弹窗同款外壳）让用户作答；
// 提交复用 Go 侧 api.AnswerQuestion(form.sessionID, answers)（按会话找到待填 form 并回复）。
// ============================================================

import { store } from '../../core/state.js';
import { api } from '../../core/apicall.js';
import { showToast, showApiError } from '../../core/utils.js';
import { resolveOpenOwner } from './permission.js';

/** 待处理的提问请求队列（按到达顺序逐个弹） */
let questionQueue = [];
/** 当前正在弹层显示的提问请求 */
let currentQuestion = null;
/** 提交中标志：防止重复点击 */
let submitting = false;

/** 权限弹窗是否正在显示（两者都挂在输入区上方，同一位置一次只显示一个浮层） */
function isPermissionVisible() {
    const m = document.getElementById('permissionModal');
    return !!(m && m.style.display !== 'none');
}

/** 按“权限弹窗优先”同步提问弹窗可见性（临时隐藏不丢已选答案：答案存在 req._answers） */
function syncQuestionVisibility() {
    const modal = document.getElementById('questionModal');
    if (!modal) return;
    if (!currentQuestion) {
        modal.style.display = 'none';
        return;
    }
    modal.style.display = isPermissionVisible() ? 'none' : 'flex';
}

// 权限弹窗显示/隐藏时让位/恢复
document.addEventListener('oc-permission-shown', function () {
    if (currentQuestion) syncQuestionVisibility();
});
document.addEventListener('oc-permission-hidden', function () {
    if (currentQuestion) syncQuestionVisibility();
});

/** 会话是否已在本客户端打开标签（含后台标签） */
function isOpenSession(sessionID) {
    return (store.openTabs || []).some(function (tab) { return tab.sessionID === sessionID; });
}

/** 取会话标题（父会话/本会话），取不到返回空串 */
function sessionTitle(sessionID) {
    if (!sessionID) return '';
    if (store.sessionMap && store.sessionMap[sessionID] && store.sessionMap[sessionID].title) {
        return store.sessionMap[sessionID].title;
    }
    const tab = (store.openTabs || []).find(function (t) { return t.sessionID === sessionID; });
    return (tab && tab.title) || '';
}

/** 切换提交/跳过按钮禁用态（防重复提交） */
function setButtonsDisabled(disabled) {
    ['btnQuestionSubmit', 'btnQuestionSkip'].forEach(function (id) {
        const el = document.getElementById(id);
        if (el) el.disabled = disabled;
    });
}

/** 弹窗中可作答的字段（跳过 hidden 与 external：它们不参与输入与必填校验） */
function answerableFields(req) {
    return ((req.form && req.form.fields) || []).filter(function (f) {
        return f && f.key && !f.hidden && f.type !== 'external';
    });
}

/**
 * 收到 form.created 时调用：判断归属并入队弹窗。
 * - 当前正在看的会话不弹（会话区 question 卡片已展示，避免双入口）；
 * - 子任务（子会话）与后台标签会话：回溯 parentID 归属到本客户端打开的会话后弹窗；
 * - 其他客户端的会话不打扰。
 * @param {object} form form.created 事件里的 data.form（id/sessionID/title/fields）
 */
export async function enqueueSubtaskQuestion(form) {
    if (!form || !form.id || !form.sessionID) return;
    const sessionID = String(form.sessionID);
    // 当前会话：由会话区 question 卡片负责
    if (sessionID === store.currentSessionId) return;
    const id = String(form.id);
    // 去重：同一表单可能因重连/补发重复到达
    if (questionQueue.some(function (r) { return r.id === id; })) return;
    // 归属判断：本客户端打开的标签会话或它们的子任务
    const owner = await resolveOpenOwner(sessionID);
    if (!owner || !owner.ok) return;
    // 异步等待期间用户可能已切到该会话：当前会话走会话区卡片，不再弹窗
    if (sessionID === store.currentSessionId) return;
    // 异步等待期间队列可能已变化，再查一次
    if (questionQueue.some(function (r) { return r.id === id; })) return;
    const ownerSessionID = owner.ownerSessionID || sessionID;
    const req = {
        id: id,
        sessionID: sessionID,
        // 不在 openTabs 即子任务子会话
        isSubtask: !isOpenSession(sessionID),
        title: sessionTitle(ownerSessionID),
        form: form,
        _answers: {},
        _errors: {},
    };
    questionQueue.push(req);
    if (!currentQuestion) showNextQuestion();
}

/**
 * 关闭指定提问弹窗（form.replied / form.cancelled 调用）。
 * 只按表单 id 出队；没有 id 时忽略（避免误清空整个队列）。
 */
export function closeSubtaskQuestion(id) {
    if (!id) return;
    const key = String(id);
    questionQueue = questionQueue.filter(function (r) { return r.id !== key; });
    if (currentQuestion && currentQuestion.id === key) {
        currentQuestion = null;
        showNextQuestion();
    }
}

/** 显示队列中的下一条提问；队列空则关闭弹窗 */
function showNextQuestion() {
    const modal = document.getElementById('questionModal');
    if (!questionQueue.length) {
        currentQuestion = null;
        if (modal) modal.style.display = 'none';
        return;
    }
    currentQuestion = questionQueue[0];
    submitting = false;
    setButtonsDisabled(false);
    renderQuestion(currentQuestion);
    // 若此时权限弹窗正显示，先隐藏提问弹窗，等权限处理完（oc-permission-hidden）再显示
    syncQuestionVisibility();
}

/** 更新底部提示（已答计数 / 字段错误） */
function updateHint(req) {
    const hint = document.getElementById('questionHint');
    const fields = answerableFields(req);
    const answered = fields.filter(function (f) {
        const v = req._answers[f.key];
        return Array.isArray(v) ? v.length > 0 : (v !== undefined && v !== '');
    }).length;
    if (hint) {
        hint.className = 'oc-qpop-hint';
        hint.textContent = '已答 ' + answered + ' / ' + fields.length;
    }
    const fieldsEl = document.getElementById('questionFields');
    if (!fieldsEl) return;
    fieldsEl.querySelectorAll('.oc-qpop-field').forEach(function (fw) {
        const key = fw.dataset.key || '';
        const errEl = fw.querySelector('.oc-qpop-err');
        const msg = (req._errors && req._errors[key]) || '';
        if (errEl) errEl.textContent = msg;
        fw.querySelectorAll('.oc-qpop-input, .oc-qpop-opt').forEach(function (el) {
            el.classList.toggle('invalid', !!msg);
        });
    });
}

/** 按当前问题渲染弹窗内容（字段按 form.fields 顺序） */
function renderQuestion(req) {
    const form = req.form || {};
    const titleText = document.getElementById('questionTitleText');
    if (titleText) {
        titleText.textContent = req.title
            ? '需要回答（' + req.title + '）'
            : (req.isSubtask ? '子任务需要回答' : '需要回答');
    }
    const tag = document.getElementById('questionTag');
    if (tag) {
        tag.textContent = req.isSubtask ? '子任务提问' : '会话提问';
        tag.className = 'oc-qpop-tag' + (req.isSubtask ? '' : ' plain');
    }
    const formTitle = document.getElementById('questionFormTitle');
    if (formTitle) formTitle.textContent = form.title || '';

    const fieldsEl = document.getElementById('questionFields');
    if (!fieldsEl) return;
    fieldsEl.innerHTML = '';

    const fields = (form.fields || []).filter(function (f) { return f && f.key && !f.hidden; });
    fields.forEach(function (field) {
        const wrap = document.createElement('div');
        wrap.className = 'oc-qpop-field';
        wrap.dataset.key = field.key;

        const title = document.createElement('div');
        title.className = 'oc-qpop-field-title';
        title.textContent = field.title || field.key;
        if (field.required) {
            const reqMark = document.createElement('span');
            reqMark.className = 'oc-qpop-req';
            reqMark.textContent = '*';
            title.appendChild(reqMark);
        }
        wrap.appendChild(title);
        if (field.description) {
            const desc = document.createElement('div');
            desc.className = 'oc-qpop-desc';
            desc.textContent = field.description;
            wrap.appendChild(desc);
        }

        // 写入答案：空值删除键（必填校验与提交都按“无答案”处理）
        const setAnswer = function (value) {
            if (value === undefined || value === null || value === '' ||
                (Array.isArray(value) && !value.length)) {
                delete req._answers[field.key];
            } else {
                req._answers[field.key] = value;
                delete req._errors[field.key];
            }
        };
        const clearRowErrors = function () {
            wrap.querySelectorAll('.oc-qpop-input, .oc-qpop-opt').forEach(function (el) {
                el.classList.remove('invalid');
            });
            const errEl = wrap.querySelector('.oc-qpop-err');
            if (errEl) errEl.textContent = '';
        };

        if (field.type === 'string' && Array.isArray(field.options) && field.options.length) {
            // 单选题：选项按钮（custom=true 时下方给自定义输入框）
            const opts = document.createElement('div');
            opts.className = 'oc-qpop-options';
            let customInput = null;
            field.options.forEach(function (opt) {
                const value = String(opt && opt.value != null ? opt.value : (opt && opt.label) || '');
                const label = String(opt && (opt.label || opt.value) || '');
                const b = document.createElement('button');
                b.type = 'button';
                b.className = 'oc-qpop-opt';
                b.dataset.value = value;
                const l = document.createElement('span');
                l.className = 'oc-qpop-opt-label';
                l.textContent = label;
                b.appendChild(l);
                if (opt && opt.description) {
                    const d = document.createElement('span');
                    d.className = 'oc-qpop-opt-desc';
                    d.textContent = opt.description;
                    b.appendChild(d);
                }
                b.addEventListener('click', function () {
                    opts.querySelectorAll('.oc-qpop-opt').forEach(function (x) { x.classList.remove('selected'); });
                    b.classList.add('selected');
                    clearRowErrors();
                    if (customInput) customInput.value = '';
                    setAnswer(value);
                    updateHint(req);
                });
                opts.appendChild(b);
            });
            wrap.appendChild(opts);
            if (field.custom) {
                customInput = document.createElement('input');
                customInput.className = 'oc-qpop-input';
                customInput.placeholder = field.placeholder || '其他（自定义输入）';
                customInput.addEventListener('input', function () {
                    const v = customInput.value.trim();
                    clearRowErrors();
                    if (v) {
                        // 自定义输入优先：保留选项高亮，清空后可回退到已选选项
                        setAnswer(v);
                    } else {
                        // 清空自定义输入后回退到已选选项（若有；选中高亮一直保留）
                        const sel = opts.querySelector('.oc-qpop-opt.selected');
                        setAnswer(sel ? sel.dataset.value : undefined);
                    }
                    updateHint(req);
                });
                wrap.appendChild(customInput);
            }
        } else if (field.type === 'multiselect') {
            // 多选题：选项按钮 toggle（custom=true 时额外允许一个自定义答案）
            const opts = document.createElement('div');
            opts.className = 'oc-qpop-options';
            const selected = [];
            let customInput = null;
            const sync = function () {
                const all = selected.slice();
                const cv = customInput ? customInput.value.trim() : '';
                if (cv) all.push(cv);
                setAnswer(all.length ? all : undefined);
                updateHint(req);
            };
            (field.options || []).forEach(function (opt) {
                const value = String(opt && opt.value != null ? opt.value : (opt && opt.label) || '');
                const label = String(opt && (opt.label || opt.value) || '');
                const b = document.createElement('button');
                b.type = 'button';
                b.className = 'oc-qpop-opt';
                b.dataset.value = value;
                const l = document.createElement('span');
                l.className = 'oc-qpop-opt-label';
                l.textContent = label;
                b.appendChild(l);
                if (opt && opt.description) {
                    const d = document.createElement('span');
                    d.className = 'oc-qpop-opt-desc';
                    d.textContent = opt.description;
                    b.appendChild(d);
                }
                b.addEventListener('click', function () {
                    const i = selected.indexOf(value);
                    if (i >= 0) { selected.splice(i, 1); b.classList.remove('selected'); }
                    else { selected.push(value); b.classList.add('selected'); }
                    clearRowErrors();
                    sync();
                });
                opts.appendChild(b);
            });
            wrap.appendChild(opts);
            if (field.custom) {
                customInput = document.createElement('input');
                customInput.className = 'oc-qpop-input';
                customInput.placeholder = field.placeholder || '其他（自定义答案，提交时计入）';
                customInput.addEventListener('input', function () {
                    clearRowErrors();
                    sync();
                });
                wrap.appendChild(customInput);
            }
        } else if (field.type === 'boolean') {
            // 布尔：是 / 否
            const opts = document.createElement('div');
            opts.className = 'oc-qpop-options';
            [['是', true], ['否', false]].forEach(function (pair) {
                const b = document.createElement('button');
                b.type = 'button';
                b.className = 'oc-qpop-opt';
                b.textContent = pair[0];
                b.addEventListener('click', function () {
                    opts.querySelectorAll('.oc-qpop-opt').forEach(function (x) { x.classList.remove('selected'); });
                    b.classList.add('selected');
                    clearRowErrors();
                    setAnswer(pair[1]);
                    updateHint(req);
                });
                opts.appendChild(b);
            });
            wrap.appendChild(opts);
        } else if (field.type === 'number' || field.type === 'integer') {
            const input = document.createElement('input');
            input.className = 'oc-qpop-input';
            input.type = 'number';
            input.placeholder = field.placeholder || '输入数字';
            // integer 限制整数步进，number 允许小数（避免浏览器默认 step=1 拦住小数）
            input.step = field.type === 'integer' ? '1' : 'any';
            if (field.minimum != null) input.min = String(field.minimum);
            if (field.maximum != null) input.max = String(field.maximum);
            if (field.default != null) input.value = String(field.default);
            input.addEventListener('input', function () {
                clearRowErrors();
                setAnswer(input.value.trim() || undefined);
                updateHint(req);
            });
            wrap.appendChild(input);
            if (field.default != null) setAnswer(String(field.default));
        } else if (field.type === 'external') {
            const ext = document.createElement('div');
            ext.className = 'oc-qpop-desc';
            ext.textContent = field.url ? ('外部表单：' + field.url) : '外部表单';
            wrap.appendChild(ext);
        } else {
            // string 无 options：文本输入
            const input = document.createElement('input');
            input.className = 'oc-qpop-input';
            input.type = 'text';
            input.placeholder = field.placeholder || '输入答案';
            if (field.default != null) input.value = String(field.default);
            input.addEventListener('input', function () {
                clearRowErrors();
                setAnswer(input.value.trim() || undefined);
                updateHint(req);
            });
            wrap.appendChild(input);
            if (field.default != null) setAnswer(String(field.default));
        }

        const errEl = document.createElement('div');
        errEl.className = 'oc-qpop-err';
        wrap.appendChild(errEl);
        fieldsEl.appendChild(wrap);
    });
    updateHint(req);
}

/** 按 form.fields 原始顺序组装答案二维数组（与 Go 侧 AnswerQuestion 的 answers 形状一致；
 *  hidden / external 字段传空（Go 侧按字段类型省略或给空数组）。 */
function buildAnswers(req) {
    return ((req.form && req.form.fields) || []).map(function (field) {
        if (!field || !field.key || field.type === 'external' || field.hidden) return [];
        const v = req._answers[field.key];
        if (v === undefined || v === null) return [];
        if (Array.isArray(v)) return v.slice();
        if (typeof v === 'boolean') return [v ? 'true' : 'false'];
        return [String(v)];
    });
}

/** 提交当前提问（主窗口「提交」按钮调用）：必填校验通过后调后端回复 */
export async function submitQuestion() {
    const req = currentQuestion;
    if (!req || submitting) return;
    req._errors = {};
    const missing = answerableFields(req).filter(function (f) {
        if (!f.required) return false;
        const v = req._answers[f.key];
        return Array.isArray(v) ? v.length === 0 : (v === undefined || v === '');
    });
    missing.forEach(function (f) { req._errors[f.key] = '此项必填'; });
    updateHint(req);
    if (missing.length) {
        const hint = document.getElementById('questionHint');
        if (hint) {
            hint.className = 'oc-qpop-hint error';
            hint.textContent = '请先回答所有必填问题（还有 ' + missing.length + ' 题）';
        }
        return;
    }
    await finishQuestion(req, buildAnswers(req), '已回答');
}

/** 跳过当前提问：提交空答案（与现有会话卡片「跳过」一致，服务端按 Unanswered 处理） */
export async function skipQuestion() {
    const req = currentQuestion;
    if (!req || submitting) return;
    await finishQuestion(req, [], '已跳过');
}

/** 调后端 AnswerQuestion 回复表单；成功后出队显示下一条，失败保留弹窗可重试 */
async function finishQuestion(req, answers, successText) {
    submitting = true;
    setButtonsDisabled(true);
    try {
        const result = await api.AnswerQuestion(req.sessionID, answers);
        if (result && result.success) {
            showToast(successText || '已回答', 'success');
            questionQueue = questionQueue.filter(function (r) { return r.id !== req.id; });
            // 等待响应期间可能已被 form.replied / cancelled 出队并切到下一条：
            // 只有当前仍显示本请求时才复位状态并切下一条，避免重建下一条 DOM / 清掉它的提交态
            if (currentQuestion && currentQuestion.id === req.id) {
                currentQuestion = null;
                submitting = false;
                setButtonsDisabled(false);
                showNextQuestion();
            }
            return;
        }
        // 仅当本请求仍在显示时提示失败；已被 form.replied / cancelled 切走时不再打扰下一条
        if (currentQuestion && currentQuestion.id === req.id) {
            showToast('回答失败: ' + ((result && result.error) || '未知错误'), 'error');
        }
    } catch (e) {
        if (currentQuestion && currentQuestion.id === req.id) {
            showApiError('回答失败: ', e);
        }
    }
    // 失败路径：仅当本请求仍在显示时恢复按钮可重试；已被事件切走时不动下一条的状态
    if (currentQuestion && currentQuestion.id === req.id) {
        submitting = false;
        setButtonsDisabled(false);
    }
}
