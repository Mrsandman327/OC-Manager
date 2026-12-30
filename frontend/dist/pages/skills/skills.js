// OpenCode 管理中心 - 技能管理视图
// 说明：ES Modules 化改造。core 层依赖静态导入；filebrowser 依赖
// 暂以 typeof 守卫调用，待 filebrowser 改造完成后改为静态 import。
import { api } from '../../core/apicall.js';
import { escapeHtml, showToast, showApiError, isBrowserRuntimeForMain } from '../../core/utils.js';
import { shortPath } from '../../core/path.js';
import { store, isRemoteWorkspaceActive } from '../../core/state.js';
import { openFileBrowserModal } from '../filebrowser/browser.js';
import { openDirBrowserModal } from '../filebrowser/dir.js';
import { showConfirm, showPrompt } from '../../core/dialog.js';
import { switchHtml } from '../../components/switch/switch.js';
import { emptyHtml } from '../../components/empty/empty.js';
import { sanitizeMarkedHtml } from '../../core/sanitize.js';
import { createModal, openModal, closeModal } from '../../components/modal/modal.js';
export let skills = [];
// 当前状态筛选：all / enabled / disabled / conflict。与搜索关键词组合生效。
var skillFilter = 'all';

// ========== 技能页顶部配置区的 UI 状态 ==========
// 来源目录：并列的多个目录，没有「当前 / 选中」概念（点击 chip 主体只执行打开）
var skillDirs = [];
// 技能方案：技能启用状态的一份份「快照 / 配方」，同样没有「当前 / 选中」概念。
// 事实依据：技能启用哪些由 opencode 全局技能目录下存在哪些软链接决定（唯一真相源）。
// 「应用方案」= 把配方写回真相源（按方案记录增删软链接）；应用后系统里只有一堆软链接，
// 没有任何地方记录「当前用的是哪个方案」，故不存在「当前方案」。
// 因此这里只维护可应用的配方清单，点击 chip 只是「执行应用动作」而非「选中」。
var skillSchemes = [];
// 应用进行中的方案名（'' 表示空闲）。这是临时的「正在执行」忙碌态，
// 用于防止异步应用未完成时连点 chip 重复触发，与「当前 / 选中」无关
var applyingScheme = '';

// 配置区使用的内联 SVG 图标（禁用 emoji，统一线性 stroke 风格）
// 文件夹图标改用 assets/文件夹.svg 遮罩（mask 机制，.oc-fb-icon 基类在 style.css）；
// 尺寸由 #view-skills .cfg-folder-icon 覆盖为 14px（对齐原 .cfg-i）
var CFG_ICON_FOLDER = '<span class="oc-fb-icon oc-fb-icon-folder cfg-folder-icon" aria-hidden="true"></span>';
var CFG_ICON_X = '<svg class="cfg-i" viewBox="0 0 24 24" aria-hidden="true"><path d="M18 6L6 18M6 6l12 12"/></svg>';
// 方案书签图标：与来源目录的文件夹图标对应，用于方案 chip 主体
var CFG_ICON_BOOKMARK = '<svg class="cfg-i" viewBox="0 0 24 24" aria-hidden="true"><path d="M19 21l-7-5-7 5V5a2 2 0 0 1 2-2h10a2 2 0 0 1 2 2z"/></svg>';
var CFG_ICON_PLUS = '<svg class="cfg-i" viewBox="0 0 24 24" aria-hidden="true"><path d="M12 5v14M5 12h14"/></svg>';

// 技能卡片图标（闪电，线性 stroke 风格，禁用 emoji）。
// 与顶部配置区的 cfg-i 图标同一视觉语言：fill:none + stroke:currentColor，
// 颜色由 .skill-icon 容器统一走 --accent，尺寸由 .skill-icon-i 控制
var SKILL_ICON = '<svg class="skill-icon-i" viewBox="0 0 24 24" aria-hidden="true"><path d="M13 2L3 14h7l-1 8 10-12h-7l1-8Z"/></svg>';

// 路径末两段作为 chip 短标签（完整路径仍保留在 title 提示里）由 core/path.js 统一实现

export async function loadSkillsData() {
    if (store.skillsLoaded) return;
    store.skillsLoaded = true;
    try {
        var result = await api.GetSkillConfig();
        skills = result.skills || [];
        renderStats(result.stats);
        renderSourceDirs(result.sourceDirs || []);
        renderSkillList();
        renderSkillFilterCounts();
        await loadSkillSchemes();
    } catch (err) {
        store.skillsLoaded = false;
        showApiError('加载技能数据失败: ', err);
    }
}

export function renderStats(stats) {
    document.getElementById('statGlobal').textContent = stats ? (stats.globalSkills || 0) : 0;
}

/** 更新筛选条上的数量：全部 / 已启用 / 未启用 / 冲突。 */
function renderSkillFilterCounts() {
    var bar = document.getElementById('skillFilterBar');
    if (!bar) return;
    var counts = {
        all: skills.length,
        enabled: skills.filter(function(s) { return !!s.linked; }).length,
        disabled: skills.filter(function(s) { return !s.linked && !s.conflict; }).length,
        conflict: skills.filter(function(s) { return !!s.conflict; }).length
    };
    bar.querySelectorAll('[data-skill-filter]').forEach(function(chip) {
        var n = chip.querySelector('.skill-filter-n');
        if (n) n.textContent = counts[chip.dataset.skillFilter] || 0;
    });
}

export function renderSkillList(filter) {
    filter = filter || '';
    var list = document.getElementById('skillList');
    if (!skills.length) {
        list.innerHTML = emptyHtml({ title: '暂无技能', size: 'sm' });
        return;
    }
    var noSourcesMode = skills.length > 0 && skills.every(function(s) { return s.noSources; });

    // 搜索关键词与状态筛选同时生效：先按名称匹配，再按启用/冲突状态过滤。
    var keyword = filter ? filter.toLowerCase() : '';
    var filtered = skills.filter(function(s) {
        if (keyword && s.name.toLowerCase().indexOf(keyword) < 0) return false;
        if (skillFilter === 'enabled') return !!s.linked;
        if (skillFilter === 'disabled') return !s.linked && !s.conflict;
        if (skillFilter === 'conflict') return !!s.conflict;
        return true;
    });
    list.innerHTML = filtered.map(function(s) {
        var safeName = escapeHtml(s.name);
        var safePath = escapeHtml(s.path);
        var safeDesc = escapeHtml(s.description || '无描述');

        // 开关的选中/禁用状态与提示文案（选中与禁用由组件接收布尔值渲染）
        var toggleTitle = s.conflict ? '冲突，不可操作' : (s.noSources ? '无来源目录，不可操作' : (s.linked ? '点击禁用' : '点击启用'));

        // 卡片结构（对齐原型）：顶部一行 = 图标 + 信息 + 右上开关；路径独立成行贴底。
        // 技能已不再区分「全局 / 项目」，故移除来源标识，仅保留「冲突」提示。
        // 打开入口：技能名与底部路径均可点击，二者共用 data-action="open-skill" 事件委托
        var html = '<div class="skill-card" data-skill="' + safeName + '" data-path="' + safePath + '">' +
            '<div class="skill-card-top">' +
                '<div class="skill-icon">' + SKILL_ICON + '</div>' +
                '<div class="skill-info">' +
                    '<div class="skill-name-row">' +
                        '<button type="button" class="skill-name skill-name-btn" data-action="open-skill" data-skill-path="' + safePath + '" title="打开技能：' + safePath + '">' + safeName + '</button>' +
                        (s.conflict ? '<span class="skill-tag conflict-tag">冲突</span>' : '') +
                    '</div>' +
                    '<div class="skill-desc">' + safeDesc + '</div>' +
                '</div>' +
                // 统一开关控件（components/switch.js）：结构与样式全项目共用一份，
                // 事件仍走 data-action="toggle-skill" 的委托，所以 data-* 原样透传。
                switchHtml({
                    checked: !!s.linked,
                    disabled: !s.enableable,
                    title: toggleTitle,
                    attrs: {
                        'data-action': 'toggle-skill',
                        'data-skill-path': s.path,
                        'data-skill-name': s.name,
                    },
                }) +
            '</div>';

        // 冲突状态：展开显示冲突来源（整行块，位于顶部信息区与底部路径之间）
        if (s.conflict && s.sources && s.sources.length > 0) {
            html += '<div class="skill-conflict-sources">该技能在 ' + s.sources.length + ' 个来源目录中存在同名冲突：';
            s.sources.forEach(function(src) {
                html += '<div class="skill-conflict-src">→ ' + escapeHtml(src.path) + '</div>';
            });
            html += '</div>';
        }

        // 路径：卡片底部独立成行，点击即打开该技能（复用 open-skill 逻辑）
        html += '<button type="button" class="skill-path" data-action="open-skill" data-skill-path="' + safePath + '" title="打开技能：' + safePath + '">' + safePath + '</button>' +
        '</div>';
        return html;
    }).join('');

    // 无来源目录提示横幅
    if (noSourcesMode && filtered.length > 0) {
        list.innerHTML += '<div class="no-sources-banner"><svg class="i" aria-hidden="true"><use href="#i-alert"></use></svg>尚未添加来源目录，当前展示的是 opencode 全局技能目录。添加来源目录后可管理启用状态。</div>';
    }

    if (!filtered.length && skills.length > 0) {
        list.innerHTML = emptyHtml({ title: '没有匹配的技能', size: 'sm' });
    }
}

// 搜索事件在 main.js 中绑定
// 技能 Modal 事件在 DOMContentLoaded 中绑定（main.js）

export function bindSkillManagerEvents() {
    // 筛选条：切换选中态后按新状态重渲染列表。
    var filterBar = document.getElementById('skillFilterBar');
    if (filterBar && !filterBar.dataset.bound) {
        filterBar.dataset.bound = 'true';
        filterBar.addEventListener('click', function(e) {
            var chip = e.target.closest('[data-skill-filter]');
            if (!chip) return;
            filterBar.querySelectorAll('[data-skill-filter]').forEach(function(c) {
                var on = c === chip;
                c.classList.toggle('active', on);
                c.setAttribute('aria-selected', on ? 'true' : 'false');
            });
            // 切换筛选后按当前状态重新渲染，搜索框里的关键字继续生效
            skillFilter = chip.dataset.skillFilter || 'all';
            var search = document.getElementById('skillSearch');
            renderSkillList(search ? search.value : '');
        });
    }

    var skillList = document.getElementById('skillList');
    if (skillList && !skillList.dataset.bound) {
        skillList.dataset.bound = 'true';
        skillList.addEventListener('click', handleSkillManagerActionClick);
        // oc-switch 把内部 checkbox 的 change 转发成 composed 自定义事件，会冒泡到这里。
        // 技能开关只由 change 驱动：click 阶段读不到新状态，且一次点击会冒泡两次。
        skillList.addEventListener('change', handleSkillToggleChange);
    }
    bindSkillConfigEvents();
    bindSkillMarketEvents();
}

// 顶部配置区事件：状态行的「更改」展开/收起开关 + 两组 chip 的事件委托
// 容器是静态结构，绑定一次即可（内容由 innerHTML 重绘，委托仍然有效）
function bindSkillConfigEvents() {
    var toggleBtn = document.getElementById('btnSkillCfgToggle');
    var inline = document.getElementById('skillCfgInline');
    if (toggleBtn && inline && !toggleBtn.dataset.bound) {
        toggleBtn.dataset.bound = 'true';
        toggleBtn.addEventListener('click', function() {
            var open = !inline.classList.contains('open');
            inline.classList.toggle('open', open);
            toggleBtn.setAttribute('aria-expanded', open ? 'true' : 'false');
        });
    }
    var dirChips = document.getElementById('skillDirChips');
    if (dirChips && !dirChips.dataset.bound) {
        dirChips.dataset.bound = 'true';
        dirChips.addEventListener('click', handleSkillConfigClick);
    }
    var planChips = document.getElementById('skillPlanChips');
    if (planChips && !planChips.dataset.bound) {
        planChips.dataset.bound = 'true';
        planChips.addEventListener('click', handleSkillConfigClick);
    }
}

// 配置区里 chip 与操作按钮的统一事件处理（6 个功能全部在此分流）
async function handleSkillConfigClick(event) {
    var target = event.target.closest('[data-action]');
    if (!target) return;
    var action = target.dataset.action;

    // ----- 来源目录 -----
    // 功能 1：添加目录
    if (action === 'add-dir') {
        await addSourceDir();
        return;
    }
    // 功能 2：打开目录（一次性动作，只读 skillDirs 中的路径，不写回任何状态）
    if (action === 'open-dir') {
        var dirToOpen = skillDirs[Number(target.dataset.dirIndex)];
        if (dirToOpen) await openSelectedSourceDir(dirToOpen);
        return;
    }
    // 功能 3：删除目录
    if (action === 'remove-dir') {
        var dirToRemove = skillDirs[Number(target.dataset.dirIndex)];
        if (dirToRemove) await removeSourceDir(dirToRemove);
        return;
    }

    // ----- 技能方案 -----
    // 功能 4：方案入库
    if (action === 'save-scheme') {
        await saveSkillScheme();
        return;
    }
    // 功能 5：点击 chip 主体 = 直接应用该方案（与来源目录「点 chip 主体执行该区块主操作」对称）。
    // 这是「执行应用动作」而非「选中」——应用后不回写任何「当前方案」状态
    if (action === 'apply-scheme') {
        await applySkillScheme(target.dataset.schemeName || '');
        return;
    }
    // 功能 6：删除方案
    if (action === 'delete-scheme') {
        await deleteSkillScheme(target.dataset.schemeName || '');
    }
}

export async function handleSkillManagerActionClick(event) {
    var target = event.target.closest('[data-action]');
    if (!target) return;
    var action = target.dataset.action;
    if (action === 'open-skill') {
        await openSkillDir(target.dataset.skillPath || '');
        return;
    }
    // 开关不在这里处理，交给 change 事件：
    //  - click 早于 oc-switch 同步 checked 属性，读到的 enable 是点击前的旧值；
    //  - 开关在 <label> 内，一次点击会向内部 input 转发，产生两次冒泡的 click。
    // 两者叠加会把「停用」当成「启用」并执行两次，最终现「文件已存在」的报错。
    if (action === 'toggle-skill') return;
}

// ========== Toggle 开关 ==========

// 正在进行中的技能切换（按技能名去重）：请求未返回前忽略同一技能的重复事件，
// 避免同一次点击或快速连点发出多个并发写操作。
var togglePending = new Set();

/** 技能开关变更：由 oc-switch 转发的 composed change 事件驱动。
 *  change 只在状态真正变化后派发一次，且此时宿主 checked 属性已同步，
 *  读到的 enable 与开关视觉状态一致。 */
export async function handleSkillToggleChange(event) {
    var target = event.target.closest('[data-action="toggle-skill"]');
    if (!target) return;
    var skillPath = target.dataset.skillPath;
    var skillName = target.dataset.skillName;
    var enable = target.checked;
    if (!skillName) return;
    if (togglePending.has(skillName)) return;
    togglePending.add(skillName);
    try {
        await toggleSkill(skillPath, skillName, enable);
    } catch (e) {
        // 失败时回滚开关到操作前的状态，再提示
        target.checked = !enable;
        showApiError('操作失败: ', e);
    } finally {
        togglePending.delete(skillName);
    }
}

/** 执行一次技能切换：成功则刷新技能列表；失败抛出，由调用方提示并回滚开关。 */
export async function toggleSkill(skillPath, skillName, enable) {
    var result = await api.ToggleSkill(skillPath, skillName, enable);
    if (result.success) {
        showToast((enable ? '已启用 ' : '已禁用 ') + skillName, 'success');
        store.skillsLoaded = false;
        await loadSkillsData();
        return;
    }
    // 失败时抛出错误，由事件处理器回滚 checkbox 状态
    throw new Error(result.error || '未知错误');
}

// 打开技能目录（复用文件浏览器）
export async function openSkillDir(skillPath) {
    try {
        openFileBrowserModal(skillPath);
    } catch (e) {
        showApiError('打开技能目录失败: ', e);
    }
}

// ========== 源目录管理 ==========

export function renderSourceDirs(dirs) {
    skillDirs = (dirs || []).slice();
    renderDirChips();
    renderSkillConfigStatus();
}

// ========== 顶部配置区渲染 ==========

// 状态行摘要：来源目录与技能方案两项完全对称——都只报数量、都不显示名称。
// 依据：技能启用状态由软链接决定，方案只是状态快照，应用后系统不记录「当前用的是哪个方案」，
// 故不存在「当前方案」，状态行不显示方案名，只报可应用方案的数量。
function renderSkillConfigStatus() {
    var srcCountEl = document.getElementById('skillSrcCount');
    if (srcCountEl) {
        srcCountEl.textContent = skillDirs.length ? skillDirs.length + ' 个目录' : '未添加';
    }

    var planCountEl = document.getElementById('skillPlanCount');
    if (planCountEl) {
        planCountEl.textContent = skillSchemes.length ? skillSchemes.length + ' 个' : '未添加';
    }

    // 展开区里的数量徽标
    var dirBadge = document.getElementById('skillDirCountBadge');
    if (dirBadge) dirBadge.textContent = skillDirs.length;
    var planBadge = document.getElementById('skillPlanCountBadge');
    if (planBadge) planBadge.textContent = skillSchemes.length;
}

// 来源目录 chip 行：
//   chip 主体点击 = 打开该目录（一次性动作，不改状态、不产生高亮）
//   chip 上的 ✕   = 删除该目录
//   末尾虚线按钮  = 添加目录
function renderDirChips() {
    var box = document.getElementById('skillDirChips');
    if (!box) return;
    // Web 端（浏览器）无法调用系统文件管理器打开本地目录。
    // 此前该动作由独立按钮承担、并在 Web 模式被隐藏；chip 方案改为点击 chip 主体触发后，
    // 需在这里区分环境：Web 端只提示不支持（点击拦截见 openSelectedSourceDir），不隐藏 chip。
    var webMode = isBrowserRuntimeForMain();
    var html = skillDirs.map(function(dir, i) {
        var safeDir = escapeHtml(dir);
        // Web 端的 chip 主体用 --noop 弱化可点击暗示（默认光标），桌面端保持原有「打开」语义
        var mainCls = 'chip-main' + (webMode ? ' chip-main--noop' : '');
        var mainTitle = webMode ? 'Web 端不支持打开本地目录：' + safeDir : '打开该目录：' + safeDir;
        return '<span class="chip">' +
            '<button type="button" class="' + mainCls + '" data-action="open-dir" data-dir-index="' + i + '" title="' + mainTitle + '">' +
                CFG_ICON_FOLDER +
                '<span class="chip-text">' + escapeHtml(shortPath(dir)) + '</span>' +
            '</button>' +
            '<button type="button" class="chip-x" data-action="remove-dir" data-dir-index="' + i + '" title="移除该来源目录">' + CFG_ICON_X + '</button>' +
        '</span>';
    }).join('');
    html += '<button type="button" class="chip-action" data-action="add-dir" title="添加一个技能来源目录">' + CFG_ICON_PLUS + '添加目录</button>';
    box.innerHTML = html;
}

// 技能方案 chip 行（结构与来源目录 chip 行完全对称）：
//   chip 主体点击 = 应用该方案（一次性动作，把配方写回软链接；不产生任何高亮 / 选中态）
//   chip 上的 ✕   = 删除该方案
//   末尾虚线按钮  = 保存为方案（把当前技能启用状态保存为一份配方）
// 概念说明：方案只是技能启用状态的一份快照（配方），应用后系统里只有软链接，
// 没有任何地方记录「当前用的是哪个方案」，所以「当前方案 / 选中方案」是误解——
// 点击 chip 只是「执行应用动作」，而非「选中」。应用进行中该 chip 呈忙碌态并禁用
function renderPlanChips() {
    var box = document.getElementById('skillPlanChips');
    if (!box) return;
    var html = skillSchemes.map(function(name) {
        var isBusy = (name === applyingScheme);
        var safeName = escapeHtml(name);
        var mainTitle = isBusy ? '正在应用方案：' + safeName : '点击应用该方案：' + safeName;
        // 应用进行中禁用所有 chip 主体与 ✕，避免连点重复触发
        var disabledAttr = applyingScheme ? ' disabled' : '';
        return '<span class="chip' + (isBusy ? ' chip--busy' : '') + '">' +
            '<button type="button" class="chip-main" data-action="apply-scheme" data-scheme-name="' + safeName + '" title="' + mainTitle + '"' + disabledAttr + '>' +
                CFG_ICON_BOOKMARK +
                '<span class="chip-text">' + safeName + '</span>' +
            '</button>' +
            '<button type="button" class="chip-x" data-action="delete-scheme" data-scheme-name="' + safeName + '" title="删除该方案"' + disabledAttr + '>' + CFG_ICON_X + '</button>' +
        '</span>';
    }).join('');
    html += '<button type="button" class="chip-action" data-action="save-scheme" title="把当前技能启用状态保存为方案">' + CFG_ICON_PLUS + '保存为方案</button>';
    box.innerHTML = html;
}

export async function addSourceDir() {
    var dir = '';
    if (isBrowserRuntimeForMain() || isRemoteWorkspaceActive()) {
        dir = await openDirBrowserModal();
    } else {
        dir = await api.OpenDirectoryDialog();
    }
    if (!dir) return;
    await performAddSourceDir(dir);
    return;
}

export async function performAddSourceDir(dir) {
    try {
        var result = await api.AddSkillSourceDir(dir);
        if (result && result.success === false) {
            showToast('添加目录失败: ' + (result.error || '未知错误'), 'error');
            return;
        }
        showToast('已添加目录: ' + dir, 'success');
        // 重新拉取并整体重绘配置区（chip 行 + 状态行）
        store.skillsLoaded = false;
        await loadSkillsData();
    } catch (err) {
        showApiError('添加目录失败: ', err);
    }
}

// 删除来源目录。dir 由 chip 上的 ✕ 传入（不再从下拉框读取）
export async function removeSourceDir(dir) {
    if (!dir) {
        showToast('请先选择要删除的来源目录', 'error');
        return;
    }
    // 查询受影响的已启用技能
    try {
        var enabledSkills = await api.GetDirEnabledSkills(dir);
        var msg = '确定删除来源目录「' + dir + '」？';
        if (enabledSkills && enabledSkills.length > 0) {
            msg = '该来源目录下有 ' + enabledSkills.length + ' 个技能当前已启用，删除后这些链接将被移除：\n' +
                enabledSkills.map(function(s) { return ' · ' + s; }).join('\n') +
                '\n\n确定删除吗？';
        }
        if (!(await showConfirm({
            title: '删除来源目录',
            message: msg,
            okText: '删除'
        }))) return;
        var result = await api.RemoveSkillSourceDir(dir);
        if (result && result.success === false) {
            showToast('删除目录失败: ' + (result.error || '未知错误'), 'error');
            return;
        }
        showToast('已删除目录: ' + dir, 'success');
        store.skillsLoaded = false;
        await loadSkillsData();
    } catch (err) {
        showApiError('删除目录失败: ', err);
    }
}

// 打开来源目录。dir 由 chip 主体点击传入。
// 这是一次性动作：不修改 skillDirs，也不产生任何选中 / 高亮状态。
export async function openSelectedSourceDir(dir) {
    if (!dir) {
        showToast('请先选择要打开的目录', 'error');
        return;
    }
    // 远端工作区的目录在远端机器上，改用站内文件浏览器查看
    if (isRemoteWorkspaceActive()) {
        openFileBrowserModal(dir);
        return;
    }
    // Web 端（浏览器）无法调用系统文件管理器打开本地目录：
    // 原实现是在 Web 模式隐藏专属按钮，chip 方案改由点击 chip 触发后必须在此拦截，
    // 否则点击会静默无效或报错。这里给出明确提示，让用户知道是环境限制而非故障。
    if (isBrowserRuntimeForMain()) {
        showToast('Web 端不支持打开本地目录，请在桌面端使用该功能', 'info');
        return;
    }
    try {
        await api.OpenDir(dir);
    } catch (err) {
        showApiError('打开目录失败: ', err);
    }
}

// ========== 技能方案管理 ==========

export async function loadSkillSchemes() {
    try {
        var schemes = await api.ListSkillSchemes();
        // 后端只返回方案名列表（配方清单）。方案没有「当前 / 选中」概念，
        // 无需回填任何「生效方案」状态，直接渲染清单即可
        skillSchemes = schemes || [];
        renderPlanChips();
        renderSkillConfigStatus();
    } catch (err) {
        console.error('加载技能方案失败:', err);
    }
}

export async function saveSkillScheme() {
    var name = await showPrompt({
        title: '保存方案',
        message: '请输入方案名称：',
        okText: '保存'
    });
    if (!name || name.trim() === '') return;
    name = name.trim();
    // 检查非法字符
    if (/[\\\/:*?"<>|]/.test(name)) {
        showToast('方案名包含非法字符（\\ / : * ? " < > |）', 'error');
        return;
    }
    try {
        var result = await api.SaveSkillScheme(name);
        if (result && result.success === false) {
            showToast('保存方案失败: ' + (result.error || '未知错误'), 'error');
            return;
        }
        showToast('已保存方案：' + name, 'success');
        // 保存只是新增一份配方，不等于已应用，也不存在「当前方案」需要维护
        await loadSkillSchemes();
    } catch (err) {
        showApiError('保存方案失败: ', err);
    }
}

// 删除技能方案。name 由 chip 上的 ✕ 传入（不再从下拉框读取）
export async function deleteSkillScheme(name) {
    if (!name) {
        showToast('请先选择要删除的方案', 'error');
        return;
    }
    if (!(await showConfirm({
        title: '删除方案',
        message: '确定删除方案「' + name + '」？',
        okText: '删除'
    }))) return;
    try {
        var result = await api.DeleteSkillScheme(name);
        if (result && result.success === false) {
            showToast('删除方案失败: ' + (result.error || '未知错误'), 'error');
            return;
        }
        showToast('已删除方案：' + name, 'success');
        // 删除只是移除一份配方；不涉及「当前方案」状态（本就不存在该状态）
        await loadSkillSchemes();
    } catch (err) {
        showApiError('删除方案失败: ', err);
    }
}

// 应用技能方案。name 由方案 chip 主体点击传入。
// 语义：把该方案（配方）写回唯一真相源——opencode 全局技能目录下的软链接。
// 应用成功后系统里只有软链接，不会记录「当前用的是哪个方案」，
// 故此处不写入任何持久状态，仅用 toast 反馈结果；下次点击只是再次执行应用动作。
export async function applySkillScheme(name) {
    // 防重复点击：上一次应用尚未结束时拒绝新的触发
    if (applyingScheme) {
        showToast('方案「' + applyingScheme + '」正在应用中，请稍候…', 'info');
        return;
    }
    if (!name) {
        showToast('请先选择要应用的方案', 'error');
        return;
    }
    applyingScheme = name;
    renderPlanChips();  // 立即进入忙碌态：chip 禁用，给出「处理中」反馈，避免连点
    try {
        var result = await api.ApplySkillScheme(name);
        var msgParts = [];
        if (result.applied && result.applied.length > 0) msgParts.push('成功应用 ' + result.applied.length + ' 个技能');
        if (result.missing && result.missing.length > 0) msgParts.push(result.missing.length + ' 个技能缺失: ' + result.missing.join(', '));
        if (result.conflicts && result.conflicts.length > 0) msgParts.push(result.conflicts.length + ' 个技能冲突: ' + result.conflicts.join(', '));
        if (result.errors && result.errors.length > 0) msgParts.push('错误: ' + result.errors.join(', '));
        showToast(msgParts.join(' | '), result.success ? 'success' : 'error');
        store.skillsLoaded = false;
        await loadSkillsData();
    } catch (err) {
        showApiError('应用方案失败: ', err);
    } finally {
        // 无论成败都退出忙碌态，恢复 chip 可点击
        applyingScheme = '';
        renderPlanChips();
        renderSkillConfigStatus();
    }
}

// ========== 在线市场（在线技能市场） ==========
var marketState = { search: "", page: 1, size: 24, total: 0, items: [], currentId: "", detail: null };

function marketEl(id) { return document.getElementById(id); }

function bindSkillMarketEvents() {
    var openBtn = marketEl('btnSkillMarket');
    if (openBtn && !openBtn.dataset.bound) {
        openBtn.dataset.bound = 'true';
        openBtn.addEventListener('click', openSkillMarket);
        var closeBtn = marketEl('btnSkillMarketClose');
        if (closeBtn) closeBtn.addEventListener('click', closeSkillMarket);
        var searchInput = marketEl('skillMarketSearch');
        if (searchInput) {
            // oc-search 会把内部 input 事件转发到宿主元素
            var searchTimer = 0;
            searchInput.addEventListener('input', function () {
                var v = (this.value || '').trim();
                clearTimeout(searchTimer);
                searchTimer = setTimeout(function () {
                    marketState.search = v;
                    loadSkillMarket(1);
                }, 300);
            });
        }
        var prev = marketEl('btnSkillMarketPrev');
        if (prev) prev.addEventListener('click', function () { if (marketState.page > 1) loadSkillMarket(marketState.page - 1); });
        var next = marketEl('btnSkillMarketNext');
        if (next) next.addEventListener('click', function () { loadSkillMarket(marketState.page + 1); });

        var grid = marketEl('skillMarketGrid');
        if (grid) grid.addEventListener('click', function (e) {
            var btn = e.target && e.target.closest ? e.target.closest('[data-market-action]') : null;
            if (!btn) return;
            var card = btn.closest('[data-market-id]');
            if (!card) return;
            var id = card.dataset.marketId;
            if (btn.dataset.marketAction === 'detail') openSkillMarketDetail(id);
            if (btn.dataset.marketAction === 'install') installSkillMarket(id, btn);
        });

    }
}

var marketModal = null;

// ensureMarketModal 用统一弹窗组件（components/modal）创建技能详情弹窗。
function ensureMarketModal() {
    if (marketModal && document.body.contains(marketModal)) return marketModal;
    marketModal = createModal({
        id: 'skillMarketModal',
        title: '技能详情',
        modalClass: 'skill-market-detail-modal',
        bodyClass: 'skill-market-detail-body',
        footerHtml: '<span class="skill-market-modal-status" id="skillMarketModalStatus"></span>' +
            '<oc-button variant="ghost" size="sm" id="btnSkillMarketModalClose">关闭</oc-button>' +
            '<oc-button variant="primary" size="sm" id="btnSkillMarketModalInstall">安装</oc-button>'
    });
    var closeBtn = marketModal.querySelector('#btnSkillMarketModalClose');
    if (closeBtn) closeBtn.addEventListener('click', closeSkillMarketDetail);
    var installBtn = marketModal.querySelector('#btnSkillMarketModalInstall');
    if (installBtn) installBtn.addEventListener('click', function () {
        installSkillMarket(this.dataset.id || marketState.currentId, this);
    });
    // 关闭后清空正文，避免下次打开闪现旧内容
    marketModal.addEventListener('modal:close', function () {
        var bodyEl = marketModal.querySelector('.modal-body');
        if (bodyEl) bodyEl.innerHTML = '';
    });
    return marketModal;
}

function openSkillMarket() {
    var view = marketEl('view-skills');
    if (!view) return;
    view.classList.add('market-open');
    marketEl('skillMarketView').hidden = false;
    if (!marketState.items.length) loadSkillMarket(1);
}

function closeSkillMarket() {
    var view = marketEl('view-skills');
    if (view) view.classList.remove('market-open');
    var m = marketEl('skillMarketView');
    if (m) m.hidden = true;
}

async function loadSkillMarket(page) {
    marketState.page = page || 1;
    var grid = marketEl('skillMarketGrid');
    grid.innerHTML = '<div class="skill-market-empty">正在加载…</div>';
    try {
        var r = await api.SearchSkillMarket(marketState.search, marketState.page, marketState.size);
        marketState.items = (r && r.items) || [];
        marketState.total = (r && r.total) || 0;
        marketState.page = (r && r.page_number) || marketState.page;
        marketState.size = (r && r.page_size) || marketState.size;
        renderSkillMarket();
    } catch (err) {
        grid.innerHTML = '<div class="skill-market-empty">加载失败：' + escapeHtml((err && err.message) || String(err)) + '</div>';
    }
}

function renderSkillMarket() {
    var grid = marketEl('skillMarketGrid');
    if (!marketState.items.length) {
        grid.innerHTML = '<div class="skill-market-empty">没有找到匹配的技能</div>';
    } else {
        grid.innerHTML = marketState.items.map(function (s) {
            return '<div class="skill-market-card" data-market-id="' + escapeHtml(s.id) + '">' +
                '<div class="skill-market-card-head">' +
                '<div class="skill-market-logo">' + escapeHtml((s.name || '?').slice(0, 1).toUpperCase()) + '</div>' +
                '<div style="min-width:0">' +
                '<div class="skill-market-name">' + escapeHtml(s.name || s.id) + '</div>' +
                '<div class="skill-market-sub">' + escapeHtml('@' + (s.developer || '') + ' · ' + (s.category || '')) + '</div>' +
                '</div></div>' +
                '<div class="skill-market-desc">' + escapeHtml(s.description || '') + '</div>' +
                '<div class="skill-market-foot">' +
                '<span class="skill-market-stat">↓ ' + (s.download_count || 0).toLocaleString() + ' 次下载</span>' +
                (s.installed ? '<span class="skill-market-badge">已安装</span>' : '') +
                '<oc-button variant="ghost" size="sm" data-market-action="detail">详情</oc-button>' +
                (s.installed ? '' : '<oc-button variant="primary" size="sm" data-market-action="install">安装</oc-button>') +
                '</div></div>';
        }).join('');
    }
    var totalPages = Math.max(1, Math.ceil(marketState.total / marketState.size));
    var info = marketEl('skillMarketPageInfo');
    if (info) info.textContent = '第 ' + marketState.page + ' / ' + totalPages + ' 页（共 ' + marketState.total + ' 个技能）';
    var prev = marketEl('btnSkillMarketPrev');
    if (prev) prev.disabled = marketState.page <= 1;
    var next = marketEl('btnSkillMarketNext');
    if (next) next.disabled = marketState.page >= totalPages;
}

async function openSkillMarketDetail(id) {
    marketState.currentId = id;
    var modal = ensureMarketModal();
    var titleEl = modal.querySelector('.modal-header h3');
    if (titleEl) titleEl.textContent = '技能详情';
    var bodyEl = modal.querySelector('.modal-body');
    if (bodyEl) bodyEl.innerHTML = '<div class="skill-market-empty">正在加载…</div>';
    var statusEl = modal.querySelector('#skillMarketModalStatus');
    if (statusEl) statusEl.textContent = '';
    openModal(modal);
    try {
        var d = await api.GetSkillMarketDetail(id);
        marketState.detail = d;
        renderSkillMarketDetail();
    } catch (err) {
        if (bodyEl) bodyEl.innerHTML = '<div class="skill-market-empty">加载详情失败：' + escapeHtml((err && err.message) || String(err)) + '</div>';
    }
}

function renderSkillMarketDetail() {
    var d = marketState.detail;
    if (!d) return;
    var modal = ensureMarketModal();
    var titleEl = modal.querySelector('.modal-header h3');
    if (titleEl) titleEl.textContent = d.name || d.id;
    var html = '';
    html += '<div class="skill-market-modal-desc">' + escapeHtml(d.description || '') + '</div>';
    html += '<div class="skill-market-modal-meta">' +
        '<span>' + escapeHtml(d.id) + '</span>' +
        '<span>分类：' + escapeHtml(d.category || '-') + '</span>' +
        '<span>许可证：' + escapeHtml(d.license || '未标注') + '</span>' +
        '<span>下载：' + (d.download_count || 0).toLocaleString() + '</span>' +
        (d.source_url ? '<span>来源：' + escapeHtml(d.source_url) + '</span>' : '') +
        '</div>';
    // SKILL.md 用全局 marked 渲染，再经白名单清洗（与知识库/文件预览同一套逻辑）
    var mdHtml = '';
    if (d.content) {
        if (typeof marked !== 'undefined') {
            mdHtml = sanitizeMarkedHtml(marked.parse(d.content, { breaks: true }));
        } else {
            mdHtml = '<pre>' + escapeHtml(d.content) + '</pre>';
        }
    }
    html += '<div class="skill-market-modal-md oc-text">' + (mdHtml || '（未获取到 SKILL.md 正文）') + '</div>';
    var bodyEl = modal.querySelector('.modal-body');
    if (bodyEl) bodyEl.innerHTML = html;
    var statusEl = modal.querySelector('#skillMarketModalStatus');
    if (statusEl) statusEl.textContent = d.installed ? ('已安装：' + (d.install_dir || '')) : '';
    var btn = modal.querySelector('#btnSkillMarketModalInstall');
    if (btn) {
        btn.style.display = d.installed ? 'none' : '';
        btn.dataset.id = d.id;
    }
}

function closeSkillMarketDetail() {
    if (marketModal) closeModal(marketModal);
}

async function installSkillMarket(id, btn) {
    if (!id) return;
    if (btn) btn.disabled = true;
    var statusEl = marketModal ? marketModal.querySelector('#skillMarketModalStatus') : null;
    if (statusEl) statusEl.textContent = '正在下载并安装…';
    try {
        var res = await api.InstallSkillMarket(id, 'master');
        if (res && res.enable_error) {
            showToast('已安装，但自动启用失败：' + res.enable_error, 'warn');
        } else {
            showToast('已安装并启用：' + ((res && res.name) || id), 'success');
        }
        marketState.items = marketState.items.map(function (s) {
            return s.id === id ? Object.assign({}, s, { installed: true }) : s;
        });
        renderSkillMarket();
        // 弹窗还开着就刷新详情（显示已安装）
        if (marketModal && marketModal.style.display === 'flex') {
            await openSkillMarketDetail(id);
        }
        // 刷新管理页的技能列表（存储守卫需要先复位）
        store.skillsLoaded = false;
        loadSkillsData();
    } catch (err) {
        showToast('安装失败：' + ((err && err.message) || String(err)), 'error');
        if (statusEl) statusEl.textContent = '';
    } finally {
        if (btn) btn.disabled = false;
    }
}
